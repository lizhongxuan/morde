package app

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"strings"
	"unicode/utf8"

	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
)

const (
	CloudDSHMainConversationTasksToolName = "morde_conversation_tasks"
	mainConversationTasksCursorAAD        = "morde/main-conversation-tasks-cursor/v2"
	mainConversationTasksCursorMaxBytes   = 16 << 10
)

// CloudDSHMainConversationTaskReader is implemented by the existing
// TaskService; a Turn never needs a synthetic Task or a Task execution lease.
type CloudDSHMainConversationTaskReader interface {
	Get(context.Context, identity.Principal, string) (TaskDetails, error)
	ListConversationTasks(context.Context, identity.Principal, string, string, ConversationTaskView, PageRequest) (TaskPage, error)
}

// CloudDSHMainConversationTaskGuard revalidates the accepted Turn, session
// lease, account, project membership, credential and current task:read scope.
type CloudDSHMainConversationTaskGuard interface {
	AuthorizeMainConversationTaskRead(context.Context, ConversationRouteClaim) error
}

// CloudDSHMainConversationTasks exposes bounded, read-only Task discovery to
// the main Agent. Mutations remain in the existing route-action transaction.
type CloudDSHMainConversationTasks struct {
	reader    CloudDSHMainConversationTaskReader
	guard     CloudDSHMainConversationTaskGuard
	snapshots ConversationTaskCandidateSnapshotStore
	sealer    *Sealer
}

func NewCloudDSHMainConversationTasks(reader CloudDSHMainConversationTaskReader,
	guard CloudDSHMainConversationTaskGuard, snapshots ConversationTaskCandidateSnapshotStore, sealer *Sealer) (*CloudDSHMainConversationTasks, error) {
	if reader == nil || guard == nil || snapshots == nil || sealer == nil {
		return nil, domain.NewError(domain.CodeInvalidArgument, "main conversation Task reader dependencies are required")
	}
	return &CloudDSHMainConversationTasks{reader: reader, guard: guard, snapshots: snapshots, sealer: sealer}, nil
}

const mainConversationTasksToolParameters = `{
	"type":"object",
	"properties":{
		"action":{"type":"string","enum":["candidates","get"]},
		"task_id":{"type":"string","minLength":8,"maxLength":8,"pattern":"^q[a-z0-9]{7}$"},
		"cursor":{"type":"string","maxLength":16384}
	},
	"required":["action"],
	"additionalProperties":false
}`

func (*CloudDSHMainConversationTasks) Definition() AgentToolDefinition {
	return AgentToolDefinition{ModelTool: ModelTool{Name: CloudDSHMainConversationTasksToolName,
		Description: "Read authorized Tasks in this conversation. Use candidates before deciding whether to create or change a Task; use get for an exact Task. A snapshot_id is present only when all current candidates were returned and can be rechecked during Task creation. If incomplete, follow next_cursor for browsing; do not claim the candidate review is complete. Similar subjects do not imply the same work. If the user's intended Task is ambiguous, ask for clarification. This tool does not modify Tasks.",
		Parameters:  json.RawMessage(mainConversationTasksToolParameters), Strict: true}, RequiredScope: identity.ScopeTaskRead}
}

type mainConversationTasksRequest struct {
	Action string `json:"action"`
	TaskID string `json:"task_id,omitempty"`
	Cursor string `json:"cursor,omitempty"`
}

type mainConversationTaskProjection struct {
	TaskID             string      `json:"task_id"`
	Objective          string      `json:"objective"`
	ObjectiveTruncated bool        `json:"objective_truncated,omitempty"`
	Status             task.Status `json:"status"`
	CurrentRevision    *int64      `json:"current_revision,omitempty"`
	DesiredRevision    *int64      `json:"desired_revision"`
	WaitingReason      string      `json:"waiting_reason,omitempty"`
}

type mainConversationTasksResponse struct {
	Status            string                           `json:"status"`
	ToolCallID        string                           `json:"tool_call_id"`
	SelectionRequired bool                             `json:"selection_required,omitempty"`
	Candidates        []mainConversationTaskProjection `json:"candidates"`
	Task              *mainConversationTaskProjection  `json:"task,omitempty"`
	Incomplete        bool                             `json:"incomplete"`
	SnapshotID        string                           `json:"snapshot_id,omitempty"`
	NextCursor        string                           `json:"next_cursor,omitempty"`
}

type mainConversationTasksCursor struct {
	Version           int64  `json:"version"`
	ServiceInstanceID string `json:"service_instance_id"`
	OwnerID           string `json:"owner_id"`
	ActorID           string `json:"actor_id"`
	ConversationID    string `json:"conversation_id"`
	ProjectID         string `json:"project_id,omitempty"`
	MessageID         string `json:"message_id"`
	TokenID           string `json:"token_id"`
	Authorization     int64  `json:"authorization"`
	SnapshotID        string `json:"snapshot_id"`
	AfterTaskID       string `json:"after_task_id"`
	PreviousCallID    string `json:"previous_call_id"`
}

func (s *CloudDSHMainConversationTasks) Execute(ctx context.Context, claim ConversationRouteClaim,
	call ModelToolCall) (AgentToolResult, error) {
	if ctx == nil || s == nil || s.reader == nil || s.guard == nil || s.snapshots == nil || s.sealer == nil {
		return AgentToolResult{}, domain.NewError(domain.CodeUnsupported, "main conversation Task reader is unavailable")
	}
	if call.Name != CloudDSHMainConversationTasksToolName || call.CallID == "" || len(call.CallID) > 256 ||
		!utf8.ValidString(call.CallID) || strings.ContainsRune(call.CallID, '\x00') ||
		len(call.Arguments) > mainConversationTasksCursorMaxBytes+1024 || !utf8.ValidString(call.Arguments) {
		return AgentToolResult{}, domain.InvalidArgument("tool_call", "main conversation Task call is invalid")
	}
	var request mainConversationTasksRequest
	if decodeStrictRuntimeResult([]byte(call.Arguments), &request) != nil ||
		len(request.Cursor) > mainConversationTasksCursorMaxBytes ||
		(request.Action == "candidates" && request.TaskID != "") ||
		(request.Action == "get" && (!domain.ValidTaskID(request.TaskID) || request.Cursor != "")) ||
		(request.Action != "candidates" && request.Action != "get") {
		return AgentToolResult{}, domain.InvalidArgument("tool_call.arguments", "main conversation Task query is invalid")
	}
	principal, err := mainConversationTaskPrincipal(claim)
	if err != nil {
		return AgentToolResult{}, err
	}
	if err := s.guard.AuthorizeMainConversationTaskRead(ctx, claim); err != nil {
		return AgentToolResult{}, err
	}
	var response mainConversationTasksResponse
	if request.Action == "get" {
		response, err = s.get(ctx, principal, claim, request.TaskID)
	} else {
		response, err = s.candidates(ctx, principal, claim, request.Cursor, call.CallID)
	}
	if err != nil {
		return AgentToolResult{}, err
	}
	// The provider's protocol call ID is not necessarily exposed to the model.
	// Return it in the authenticated result for create_task and later control.
	response.ToolCallID = call.CallID
	if err := s.guard.AuthorizeMainConversationTaskRead(ctx, claim); err != nil {
		return AgentToolResult{}, err
	}
	encoded, err := json.Marshal(response)
	if err != nil || len(encoded) > maxAgentToolOutputBytes {
		return AgentToolResult{}, domain.NewError(domain.CodeResultTooLarge, "main conversation Task result is unavailable")
	}
	return AgentToolResult{Status: AgentToolSucceeded, Output: string(encoded)}, nil
}

// MainConversationTaskToolResultTarget extracts only a target and its
// observed revision from a settled, authenticated tool result. Callers must
// independently verify its Turn/checkpoint binding and current authorization.
func MainConversationTaskToolResultTarget(result AgentToolResult, taskID string, revision int64, callID string) (ConversationRouteCandidate, bool) {
	if result.Status != AgentToolSucceeded || !domain.ValidTaskID(taskID) || revision < 0 || !ValidDSHModelToolCallID(callID) ||
		len(result.Output) == 0 || len(result.Output) > maxAgentToolOutputBytes {
		return ConversationRouteCandidate{}, false
	}
	var response mainConversationTasksResponse
	if decodeStrictRuntimeResult([]byte(result.Output), &response) != nil || response.Status != "ok" || response.ToolCallID != callID {
		return ConversationRouteCandidate{}, false
	}
	items := append([]mainConversationTaskProjection(nil), response.Candidates...)
	if response.Task != nil {
		items = append(items, *response.Task)
	}
	var found *mainConversationTaskProjection
	for index := range items {
		item := &items[index]
		if item.TaskID != taskID {
			continue
		}
		if found != nil || item.DesiredRevision == nil || *item.DesiredRevision != revision ||
			!activeConversationRouteTask(item.Status) {
			return ConversationRouteCandidate{}, false
		}
		found = item
	}
	if found == nil {
		return ConversationRouteCandidate{}, false
	}
	return ConversationRouteCandidate{TaskID: found.TaskID, Status: found.Status, Revision: revision,
		Objective: found.Objective, ObjectiveTruncated: found.ObjectiveTruncated}, true
}

// MainConversationTaskToolResultSnapshot proves that a delivered candidate
// result was complete and carried the exact server-issued snapshot handle.
// The caller must separately authenticate the result/checkpoint and validate
// the snapshot against the current database state in the creation transaction.
func MainConversationTaskToolResultSnapshot(result AgentToolResult, snapshotID, callID string) bool {
	if result.Status != AgentToolSucceeded || snapshotID == "" || !ValidDSHModelToolCallID(callID) || len(result.Output) == 0 ||
		len(result.Output) > maxAgentToolOutputBytes {
		return false
	}
	var response mainConversationTasksResponse
	if decodeStrictRuntimeResult([]byte(result.Output), &response) != nil {
		return false
	}
	return response.Status == "ok" && response.ToolCallID == callID && response.SelectionRequired && !response.Incomplete && response.NextCursor == "" &&
		response.Task == nil && response.Candidates != nil && response.SnapshotID == snapshotID && len(response.Candidates) <= 64
}

// MainConversationTaskToolResultNextCursor confirms that a checkpointed
// previous page actually returned the exact continuation cursor and boundary.
// The Store authenticates the enclosing result and checks its Turn/session.
func MainConversationTaskToolResultNextCursor(result AgentToolResult, previousCallID, cursor, afterTaskID string) bool {
	if result.Status != AgentToolSucceeded || !ValidDSHModelToolCallID(previousCallID) || cursor == "" ||
		len(cursor) > mainConversationTasksCursorMaxBytes || !domain.ValidTaskID(afterTaskID) || len(result.Output) == 0 ||
		len(result.Output) > maxAgentToolOutputBytes {
		return false
	}
	var response mainConversationTasksResponse
	if decodeStrictRuntimeResult([]byte(result.Output), &response) != nil || response.Status != "ok" ||
		response.ToolCallID != previousCallID || !response.SelectionRequired || !response.Incomplete ||
		response.NextCursor != cursor || response.SnapshotID != "" || response.Task != nil ||
		len(response.Candidates) == 0 || len(response.Candidates) > 64 ||
		response.Candidates[len(response.Candidates)-1].TaskID != afterTaskID {
		return false
	}
	seen := make(map[string]struct{}, len(response.Candidates))
	for _, candidate := range response.Candidates {
		if !domain.ValidTaskID(candidate.TaskID) || candidate.DesiredRevision == nil || *candidate.DesiredRevision < 0 ||
			!activeConversationRouteTask(candidate.Status) {
			return false
		}
		if _, exists := seen[candidate.TaskID]; exists {
			return false
		}
		seen[candidate.TaskID] = struct{}{}
	}
	return true
}

func mainConversationTaskPrincipal(claim ConversationRouteClaim) (identity.Principal, error) {
	kind := identity.Kind(claim.Authorization.Kind)
	if claim.ExecutionVersion != ConversationRouteExecutionVersionMainAgent || claim.MainAgentSessionLeaseVersion < 1 ||
		!domain.ValidServiceInstanceID(claim.ServiceInstanceID) || !domain.ValidMessageID(claim.Message.ID) ||
		!domain.ValidConversationID(claim.Message.ConversationID) || !domain.ValidUserID(claim.Message.OwnerID) ||
		!domain.ValidUserID(claim.Message.ActorID) || !domain.ValidTokenID(claim.Authorization.TokenID) ||
		claim.Authorization.Version < 1 || claim.LeaseOwner == "" || claim.LeaseVersion < 1 {
		return identity.Principal{}, domain.NewError(domain.CodeForbidden, "main conversation Task access is unavailable")
	}
	if kind != identity.KindSession && kind != identity.KindClient ||
		kind == identity.KindSession && claim.Authorization.ClientInstallationID != "" ||
		kind == identity.KindClient && !domain.ValidClientInstallationID(claim.Authorization.ClientInstallationID) {
		return identity.Principal{}, domain.NewError(domain.CodeForbidden, "main conversation Task access is unavailable")
	}
	principal := identity.Principal{UserID: claim.Message.ActorID, Role: identity.RoleUser, Kind: kind,
		TokenID: claim.Authorization.TokenID, ClientInstallationID: claim.Authorization.ClientInstallationID}
	for _, scope := range claim.Authorization.Scopes {
		principal.Scopes = append(principal.Scopes, identity.Scope(scope))
	}
	if !principal.HasScope(identity.ScopeTaskRead) {
		return identity.Principal{}, domain.NewError(domain.CodeForbidden, "main conversation Task access is unavailable")
	}
	return principal, nil
}

func mainConversationTaskMatchesScope(value task.Task, claim ConversationRouteClaim) bool {
	return domain.ValidTaskID(value.ID) && !value.InternalTool && value.OwnerID == claim.Message.OwnerID &&
		value.InitiatorID == claim.Message.ActorID && value.ConversationID == claim.Message.ConversationID &&
		value.ProjectID == claim.Input.ProjectID
}

func mainConversationTaskMatches(value task.Task, claim ConversationRouteClaim) bool {
	return mainConversationTaskMatchesScope(value, claim) && value.DesiredRevision != nil && *value.DesiredRevision >= 0
}

func mainConversationTaskProjectionFor(value task.Task) mainConversationTaskProjection {
	waitingReason := ""
	if value.WaitingReason != "" {
		waitingReason = safeTaskActivityState(value.WaitingReason)
	}
	return mainConversationTaskProjection{TaskID: value.ID, Objective: clipTaskActivityText(value.Objective, 512),
		ObjectiveTruncated: len(strings.TrimSpace(value.Objective)) > 512,
		Status:             value.Status, CurrentRevision: cloneTaskRevision(value.CurrentRevision),
		DesiredRevision: cloneTaskRevision(value.DesiredRevision), WaitingReason: waitingReason}
}

func (s *CloudDSHMainConversationTasks) get(ctx context.Context, principal identity.Principal,
	claim ConversationRouteClaim, taskID string) (mainConversationTasksResponse, error) {
	first, err := s.reader.Get(ctx, principal, taskID)
	if err != nil {
		return mainConversationTasksResponse{}, err
	}
	if first.ReadRestricted || first.Task.ID != taskID || !mainConversationTaskMatches(first.Task, claim) {
		return mainConversationTasksResponse{}, domain.NewError(domain.CodeNotFound, "task not found")
	}
	current, err := s.reader.Get(ctx, principal, taskID)
	if err != nil || current.ReadRestricted || current.Task.ID != taskID || !mainConversationTaskMatches(current.Task, claim) ||
		!sameTaskActivityRevision(first.Task.DesiredRevision, current.Task.DesiredRevision) ||
		!sameTaskActivityRevision(first.Task.CurrentRevision, current.Task.CurrentRevision) ||
		!sameCloudDSHAuthorization(first.Task.Authorization, current.Task.Authorization) {
		return mainConversationTasksResponse{}, domain.NewError(domain.CodeConflict, "task changed while it was being read")
	}
	projection := mainConversationTaskProjectionFor(current.Task)
	return mainConversationTasksResponse{Status: "ok", Task: &projection}, nil
}

func (s *CloudDSHMainConversationTasks) candidates(ctx context.Context, principal identity.Principal,
	claim ConversationRouteClaim, cursor, callID string) (mainConversationTasksResponse, error) {
	var page ConversationTaskCandidateSnapshot
	previousAfter := ""
	var err error
	if cursor == "" {
		page, err = s.snapshots.CaptureConversationTaskCandidateSnapshot(ctx, claim)
	} else {
		state, ok := s.openCursor(claim, cursor)
		if !ok || state.PreviousCallID == callID {
			return mainConversationTasksResponse{}, domain.InvalidArgument("cursor", "Task candidate cursor is invalid")
		}
		page, err = s.snapshots.ReadConversationTaskCandidatePage(ctx, claim, state.SnapshotID, state.AfterTaskID, state.PreviousCallID, cursor)
		previousAfter = state.AfterTaskID
		if err == nil && page.SnapshotID != state.SnapshotID {
			return mainConversationTasksResponse{}, domain.NewError(domain.CodeConflict, "Task candidate snapshot changed")
		}
	}
	if err != nil {
		return mainConversationTasksResponse{}, err
	}
	return s.completeCandidates(ctx, principal, claim, page, callID, previousAfter)
}

func (s *CloudDSHMainConversationTasks) completeCandidates(ctx context.Context, principal identity.Principal,
	claim ConversationRouteClaim, snapshot ConversationTaskCandidateSnapshot, callID, previousAfter string) (mainConversationTasksResponse, error) {
	if !validMainConversationTaskSnapshotID(snapshot.SnapshotID) || len(snapshot.Candidates) > 64 ||
		(previousAfter != "" && len(snapshot.Candidates) == 0) ||
		(snapshot.Incomplete && (len(snapshot.Candidates) == 0 || snapshot.NextAfterTaskID != snapshot.Candidates[len(snapshot.Candidates)-1].TaskID)) ||
		(!snapshot.Incomplete && snapshot.NextAfterTaskID != "") {
		return mainConversationTasksResponse{}, domain.NewError(domain.CodeInvalidState, "Task candidate snapshot is unavailable")
	}
	response := mainConversationTasksResponse{Status: "ok", SelectionRequired: true, Incomplete: snapshot.Incomplete,
		Candidates: make([]mainConversationTaskProjection, 0, len(snapshot.Candidates))}
	pageAuthorized := true
	seen := make(map[string]struct{}, len(snapshot.Candidates))
	lastID := previousAfter
	for _, candidate := range snapshot.Candidates {
		if !domain.ValidTaskID(candidate.TaskID) || candidate.InitiatorID != claim.Message.ActorID ||
			candidate.TaskID <= lastID || candidate.Revision < 0 || !activeConversationRouteTask(candidate.Status) {
			return mainConversationTasksResponse{}, domain.NewError(domain.CodeInvalidState, "Task candidate identity is invalid")
		}
		lastID = candidate.TaskID
		if _, exists := seen[candidate.TaskID]; exists {
			return mainConversationTasksResponse{}, domain.NewError(domain.CodeInvalidState, "Task candidate identity is duplicated")
		}
		seen[candidate.TaskID] = struct{}{}
		fresh, err := s.get(ctx, principal, claim, candidate.TaskID)
		if err != nil || fresh.Task == nil {
			if err != nil && domain.CodeOf(err) != domain.CodeNotFound && domain.CodeOf(err) != domain.CodeForbidden && domain.CodeOf(err) != domain.CodeConflict {
				return mainConversationTasksResponse{}, err
			}
			response.Incomplete, pageAuthorized = true, false
			continue
		}
		if fresh.Task.DesiredRevision == nil || *fresh.Task.DesiredRevision != candidate.Revision || fresh.Task.Status != candidate.Status {
			response.Incomplete, pageAuthorized = true, false
			continue
		}
		// Keep the complete candidate list bounded; callers can use get for a
		// longer objective without treating a shortened title as a full match.
		if len(fresh.Task.Objective) > 160 {
			fresh.Task.Objective = clipTaskActivityText(fresh.Task.Objective, 160)
			fresh.Task.ObjectiveTruncated = true
		}
		response.Candidates = append(response.Candidates, *fresh.Task)
	}
	if pageAuthorized {
		if err := s.snapshots.ValidateConversationTaskCandidateSnapshot(ctx, claim, snapshot.SnapshotID); err != nil {
			return mainConversationTasksResponse{}, err
		}
		if snapshot.Incomplete {
			var err error
			response.NextCursor, err = s.sealCursor(claim, snapshot.SnapshotID, snapshot.NextAfterTaskID, callID)
			if err != nil {
				return mainConversationTasksResponse{}, err
			}
		} else {
			response.SnapshotID = snapshot.SnapshotID
		}
	}
	return response, nil
}

func validMainConversationTaskSnapshotID(id string) bool {
	if len(id) != len("cands_")+32 || !strings.HasPrefix(id, "cands_") {
		return false
	}
	for _, c := range id[len("cands_"):] {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func (s *CloudDSHMainConversationTasks) sealCursor(claim ConversationRouteClaim, snapshotID, afterTaskID, previousCallID string) (string, error) {
	if !validMainConversationTaskSnapshotID(snapshotID) || !domain.ValidTaskID(afterTaskID) || !ValidDSHModelToolCallID(previousCallID) {
		return "", domain.NewError(domain.CodeInvalidState, "Task candidate cursor is unavailable")
	}
	value := mainConversationTasksCursor{Version: 2, ServiceInstanceID: claim.ServiceInstanceID,
		OwnerID: claim.Message.OwnerID, ActorID: claim.Message.ActorID, ConversationID: claim.Message.ConversationID,
		ProjectID: claim.Input.ProjectID, MessageID: claim.Message.ID, TokenID: claim.Authorization.TokenID,
		Authorization: claim.Authorization.Version, SnapshotID: snapshotID, AfterTaskID: afterTaskID, PreviousCallID: previousCallID}
	encoded, err := json.Marshal(value)
	if err != nil {
		return "", domain.NewError(domain.CodeInternal, "Task candidate cursor could not be encoded")
	}
	sealed, err := s.sealer.SealWithAAD(encoded, []byte(mainConversationTasksCursorAAD))
	if err != nil {
		return "", domain.NewError(domain.CodeInternal, "Task candidate cursor could not be sealed")
	}
	token := base64.RawURLEncoding.EncodeToString(sealed)
	if len(token) > mainConversationTasksCursorMaxBytes {
		return "", domain.NewError(domain.CodeResultTooLarge, "Task candidate cursor is too large")
	}
	return token, nil
}

func (s *CloudDSHMainConversationTasks) openCursor(claim ConversationRouteClaim, token string) (mainConversationTasksCursor, bool) {
	sealed, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return mainConversationTasksCursor{}, false
	}
	encoded, err := s.sealer.OpenWithAAD(sealed, []byte(mainConversationTasksCursorAAD))
	if err != nil {
		return mainConversationTasksCursor{}, false
	}
	var value mainConversationTasksCursor
	decoder := json.NewDecoder(strings.NewReader(string(encoded)))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&value) != nil || decoder.Decode(&struct{}{}) != io.EOF || value.Version != 2 ||
		value.ServiceInstanceID != claim.ServiceInstanceID || value.OwnerID != claim.Message.OwnerID ||
		value.ActorID != claim.Message.ActorID || value.ConversationID != claim.Message.ConversationID ||
		value.ProjectID != claim.Input.ProjectID || value.MessageID != claim.Message.ID ||
		value.TokenID != claim.Authorization.TokenID || value.Authorization != claim.Authorization.Version ||
		!validMainConversationTaskSnapshotID(value.SnapshotID) || !domain.ValidTaskID(value.AfterTaskID) || !ValidDSHModelToolCallID(value.PreviousCallID) {
		return mainConversationTasksCursor{}, false
	}
	return value, true
}
