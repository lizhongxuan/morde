package app

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
)

const (
	// TaskAgentActivityReasoningSummaryMarker distinguishes a public model
	// summary from the provider's private reasoning content in a DSH block.
	TaskAgentActivityReasoningSummaryMarker = "[morde:reasoning-summary:v1]\n"

	taskActivityMaxReadBytes  = 8 << 20
	taskActivityMaxSegments   = 256
	taskActivityMaxEvents     = 10_000
	taskActivityMaxItems      = 500
	taskActivityPageItems     = 8
	taskActivityPreviewBytes  = 64
	taskActivityContentBytes  = 32 << 10
	taskActivityPageBytes     = 32 << 10
	taskActivityMaxCursorSize = 8192
	taskActivityCursorPrefix  = "morde-task-activity-cursor-v1\n"
)

// TaskActivityRequest selects one Agent's activity or task-level activity.
// Cursor pages older records; AfterCursor reads additions after a watermark.
type TaskActivityRequest struct {
	AgentID     string `json:"agent_id,omitempty"`
	Scope       string `json:"scope,omitempty"`
	Cursor      string `json:"cursor,omitempty"`
	AfterCursor string `json:"after_cursor,omitempty"`
}

type TaskActivityWatermark struct {
	Source   string `json:"source"`
	Sequence int64  `json:"sequence"`
}

type TaskActivityRecord struct {
	ID                 string     `json:"id"`
	AgentID            *string    `json:"agent_id"`
	DisplayName        *string    `json:"display_name"`
	TaskVersion        *int64     `json:"task_version"`
	Type               string     `json:"type"`
	Title              string     `json:"title"`
	Preview            *string    `json:"preview"`
	Status             string     `json:"status"`
	ContentState       string     `json:"content_state"`
	EvidenceState      string     `json:"evidence_state,omitempty"`
	OutputCaptureState string     `json:"output_capture_state,omitempty"`
	CreatedAt          *time.Time `json:"created_at"`
	StepID             *string    `json:"step_id"`
	CallID             *string    `json:"call_id"`
	EventSequence      *int64     `json:"event_sequence"`
	EventIndex         *int       `json:"event_index"`
}

type TaskActivityPage struct {
	TaskID          string                  `json:"task_id"`
	AgentID         *string                 `json:"agent_id"`
	Scope           string                  `json:"scope"`
	Items           []TaskActivityRecord    `json:"items"`
	Watermarks      []TaskActivityWatermark `json:"watermarks"`
	WatermarkCursor string                  `json:"watermark_cursor"`
	NextAfterCursor *string                 `json:"next_after_cursor"`
	HasMoreAfter    bool                    `json:"has_more_after"`
	NextCursor      *string                 `json:"next_cursor"`
}

type TaskActivityContentPage struct {
	ID           string  `json:"id"`
	Source       string  `json:"source"`
	Completeness string  `json:"completeness"`
	Content      *string `json:"content"`
	NextCursor   *string `json:"next_cursor"`
}

type taskActivityCursor struct {
	Version             int    `json:"v"`
	ActorID             string `json:"actor_id"`
	TaskID              string `json:"task_id"`
	Scope               string `json:"scope"`
	AgentID             string `json:"agent_id,omitempty"`
	Mode                string `json:"mode"`
	TaskWatermark       int64  `json:"task_watermark"`
	AgentWatermark      int64  `json:"agent_watermark"`
	TaskTarget          int64  `json:"task_target"`
	AgentTarget         int64  `json:"agent_target"`
	TaskBeforeSequence  int64  `json:"task_before_sequence"`
	AgentBeforeSequence int64  `json:"agent_before_sequence"`
	AgentBeforeIndex    int    `json:"agent_before_index"`
	TaskResumeFrom      int64  `json:"task_resume_from"`
	AgentResumeFrom     int64  `json:"agent_resume_from"`
	TaskOffset          int    `json:"task_offset"`
	AgentOffset         int    `json:"agent_offset"`
	TaskDone            bool   `json:"task_done"`
	AgentDone           bool   `json:"agent_done"`
	Initial             bool   `json:"initial,omitempty"`
	RecordID            string `json:"record_id,omitempty"`
	ContentOffset       int    `json:"content_offset"`
}

type taskActivityRecordIdentity struct {
	Version        int    `json:"v"`
	TaskID         string `json:"task_id"`
	Source         string `json:"source"`
	AgentID        string `json:"agent_id,omitempty"`
	RelatedAgentID string `json:"related_agent_id,omitempty"`
	Sequence       int64  `json:"sequence"`
	Index          int    `json:"index"`
	Type           string `json:"type"`
	StepID         string `json:"step_id,omitempty"`
	CallID         string `json:"call_id,omitempty"`
	TaskRevision   *int64 `json:"task_revision,omitempty"`
}

type taskActivityProjection struct {
	Record       TaskActivityRecord
	Source       string
	Content      string
	Completeness string
	Sequence     int64
	Index        int
	Identity     taskActivityRecordIdentity
}

type taskActivityBudget struct {
	segments int
	events   int
	bytes    int
}

type taskActivityCheckpointEvent struct {
	Sequence int64           `json:"seq"`
	Type     string          `json:"type"`
	Data     json.RawMessage `json:"data"`
}

type taskActivityEventData struct {
	Turn    int64 `json:"turn"`
	Message struct {
		Role    string `json:"role"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	} `json:"message"`
	Reason struct {
		Kind string `json:"kind"`
	} `json:"reason"`
}

type taskActivityCheckpointEnvelope struct {
	Header struct {
		ID string `json:"id"`
	} `json:"header"`
	FromSeq *int64                        `json:"from_seq"`
	Events  []taskActivityCheckpointEvent `json:"events"`
}

type taskActivityPlanEventIdentity struct {
	StepID       string `json:"step_id"`
	Sequence     int64  `json:"sequence"`
	TaskRevision int64  `json:"task_revision"`
	PlanRevision int64  `json:"plan_revision"`
	Detail       struct {
		CallID         string `json:"call_id"`
		AgentSessionID string `json:"agent_session_id"`
	} `json:"detail"`
}

type taskActivityStepEventIdentity struct {
	StepID   string          `json:"step_id"`
	Sequence int64           `json:"sequence"`
	Kind     string          `json:"kind"`
	Status   task.StepStatus `json:"status"`
	Detail   struct {
		Tool   string `json:"tool"`
		CallID string `json:"call_id"`
	} `json:"detail"`
}

func (s *TaskService) GetTaskActivityPage(ctx context.Context, principal identity.Principal, taskID string,
	request TaskActivityRequest) (TaskActivityPage, error) {
	details, err := s.taskActivityAuthorizedDetails(ctx, principal, taskID)
	if err != nil {
		return TaskActivityPage{}, err
	}
	if details.ConversationDeliveryBlockedReason != "" {
		return TaskActivityPage{}, TaskConversationContentUnavailable()
	}
	scope, agent, err := taskActivityScope(details, request.AgentID, request.Scope)
	if err != nil {
		return TaskActivityPage{}, err
	}
	if len(request.Cursor) > taskActivityMaxCursorSize || len(request.AfterCursor) > taskActivityMaxCursorSize ||
		(request.Cursor != "" && request.AfterCursor != "") {
		return TaskActivityPage{}, domain.InvalidArgument("cursor", "activity cursor is invalid")
	}
	if s.agentActivityHistory == nil || s.agentActivityHistory.sealer == nil {
		return TaskActivityPage{}, domain.NewError(domain.CodeUnsupported, "task Agent activity history is unavailable")
	}
	var page TaskActivityPage
	if scope == "unassigned" {
		page, err = s.getUnassignedTaskActivityPage(ctx, principal, details, request)
	} else {
		page, err = s.getAgentTaskActivityPage(ctx, principal, details, agent, request)
	}
	if err != nil {
		return TaskActivityPage{}, err
	}
	// Activity titles and previews can contain result text. If the Task was
	// blocked while its checkpoint was read, do not return any projection.
	latest, err := s.Get(ctx, principal, taskID)
	if err != nil {
		return TaskActivityPage{}, err
	}
	if latest.ConversationDeliveryBlockedReason != "" {
		return TaskActivityPage{}, TaskConversationContentUnavailable()
	}
	return page, nil
}

func (s *TaskService) GetTaskActivityContentPage(ctx context.Context, principal identity.Principal, taskID, recordID,
	cursor string) (TaskActivityContentPage, error) {
	details, err := s.taskActivityAuthorizedDetails(ctx, principal, taskID)
	if err != nil {
		return TaskActivityContentPage{}, err
	}
	if details.ConversationDeliveryBlockedReason != "" {
		return TaskActivityContentPage{}, TaskConversationContentUnavailable()
	}
	if len(recordID) == 0 || len(recordID) > 2048 || len(cursor) > taskActivityMaxCursorSize {
		return TaskActivityContentPage{}, domain.InvalidArgument("record_id", "activity record identity is invalid")
	}
	if s.agentActivityHistory == nil || s.agentActivityHistory.sealer == nil {
		return TaskActivityContentPage{}, domain.NewError(domain.CodeUnsupported, "task Agent activity history is unavailable")
	}
	identityValue, ok := decodeTaskActivityRecordID(recordID)
	if !ok {
		return unavailableTaskActivityContent(recordID, "unavailable"), nil
	}
	if identityValue.TaskID != taskID {
		return unavailableTaskActivityContent(recordID, "unavailable"), nil
	}
	if identityValue.Type == "unavailable" || identityValue.Source == "delegation" ||
		identityValue.Source == "task-plan-gap" || identityValue.Source == "unavailable" {
		return unavailableTaskActivityContent(recordID, activityDetailSource(identityValue.Source)), nil
	}
	scope, agent, err := taskActivityScope(details, identityValue.AgentID, "")
	if identityValue.Source == "task-plan" {
		scope, agent = "agent", nil
		if identityValue.AgentID == "" {
			scope = "unassigned"
		} else {
			for index := range details.Agents {
				if details.Agents[index].ID == identityValue.AgentID {
					agent = &details.Agents[index]
					break
				}
			}
			if agent == nil {
				return unavailableTaskActivityContent(recordID, "task_events"), nil
			}
		}
	} else if err != nil {
		return unavailableTaskActivityContent(recordID, "agent_checkpoint"), nil
	}
	parsed := taskActivityCursor{}
	if cursor != "" {
		var decodeErr error
		parsed, decodeErr = s.openTaskActivityCursor(cursor, principal.UserID, taskID, scope, identityValue.AgentID)
		if decodeErr != nil || parsed.Mode != "content" || parsed.RecordID != recordID || parsed.ContentOffset < 0 {
			return TaskActivityContentPage{}, domain.InvalidArgument("cursor", "activity content cursor is invalid")
		}
	}
	page, err := s.readTaskActivityContent(ctx, principal, details, identityValue, agent, parsed.ContentOffset, parsed)
	if err != nil {
		return TaskActivityContentPage{}, err
	}
	latest, err := s.Get(ctx, principal, taskID)
	if err != nil {
		return TaskActivityContentPage{}, err
	}
	if latest.ConversationDeliveryBlockedReason != "" {
		return TaskActivityContentPage{}, TaskConversationContentUnavailable()
	}
	return page, nil
}

func (s *TaskService) taskActivityAuthorizedDetails(ctx context.Context, principal identity.Principal, taskID string) (TaskDetails, error) {
	if s == nil {
		return TaskDetails{}, domain.NewError(domain.CodeInternal, "task service is unavailable")
	}
	details, err := s.Get(ctx, principal, taskID)
	if err != nil {
		return TaskDetails{}, err
	}
	if details.ReadRestricted {
		return TaskDetails{}, domain.NewError(domain.CodeForbidden, "task activity is unavailable with the current permissions")
	}
	return details, nil
}

func taskActivityScope(details TaskDetails, agentID, requestedScope string) (string, *TaskAgentExecution, error) {
	if agentID != "" {
		if requestedScope != "" && requestedScope != "agent" {
			return "", nil, domain.InvalidArgument("scope", "activity scope does not match the Agent filter")
		}
		if !adminAgentCheckpointSessionID.MatchString(agentID) {
			return "", nil, domain.InvalidArgument("agent_id", "Agent identity is invalid")
		}
		for index := range details.Agents {
			if details.Agents[index].ID == agentID {
				return "agent", &details.Agents[index], nil
			}
		}
		return "", nil, domain.NewError(domain.CodeNotFound, "task Agent not found")
	}
	if requestedScope != "unassigned" {
		return "", nil, domain.InvalidArgument("scope", "activity requires an Agent ID or unassigned scope")
	}
	return "unassigned", nil, nil
}

func (s *TaskService) getUnassignedTaskActivityPage(ctx context.Context, principal identity.Principal, details TaskDetails,
	request TaskActivityRequest) (TaskActivityPage, error) {
	budget := &taskActivityBudget{}
	target := details.Task.EventSequence
	if target < 0 {
		target = 0
	}
	watermark := target
	before := target + 1
	var nextHistory *string
	if request.Cursor != "" {
		parsed, err := s.openTaskActivityCursor(request.Cursor, principal.UserID, details.Task.ID, "unassigned", "")
		if err != nil || parsed.Mode != "history" || parsed.TaskWatermark < 0 || parsed.TaskBeforeSequence < 0 {
			return TaskActivityPage{}, domain.InvalidArgument("cursor", "activity history cursor is invalid")
		}
		target, before = parsed.TaskWatermark, parsed.TaskBeforeSequence
		watermark = target
	} else if request.AfterCursor != "" {
		parsed, err := s.openTaskActivityCursor(request.AfterCursor, principal.UserID, details.Task.ID, "unassigned", "")
		if err != nil || (parsed.Mode != "watermark" && parsed.Mode != "after") {
			return TaskActivityPage{}, domain.InvalidArgument("after_cursor", "activity continuation cursor is invalid")
		}
		return s.getUnassignedTaskActivityAfter(ctx, principal, details, parsed, budget)
	}

	plans, nextBoundary, hasOlder, _, err := s.readTaskPlanActivityHistory(ctx, principal, details, target, before, "", budget)
	if err != nil {
		return TaskActivityPage{}, err
	}

	filtered := make([]taskActivityProjection, 0, len(plans))
	for _, record := range plans {
		if record.Record.AgentID == nil {
			filtered = append(filtered, record)
		}
	}
	sort.Slice(filtered, func(i, j int) bool { return filtered[i].Sequence < filtered[j].Sequence })
	items := make([]TaskActivityRecord, 0, taskActivityPageItems)
	for _, record := range filtered {
		items = append(items, record.Record)
	}
	if hasOlder && nextBoundary >= 1 {
		// The cursor carries the next exclusive Task-event sequence.
		state := taskActivityCursor{Mode: "history", TaskWatermark: target, AgentWatermark: -1,
			TaskBeforeSequence: nextBoundary, AgentBeforeSequence: -1}
		token, sealErr := s.sealTaskActivityCursor(principal.UserID, details.Task.ID, "unassigned", "", state)
		if sealErr != nil {
			return TaskActivityPage{}, sealErr
		}
		nextHistory = &token
	}
	watermarkToken, err := s.sealTaskActivityCursor(principal.UserID, details.Task.ID, "unassigned", "", taskActivityCursor{
		Mode: "watermark", TaskWatermark: watermark, AgentWatermark: -1,
	})
	if err != nil {
		return TaskActivityPage{}, err
	}
	page := TaskActivityPage{TaskID: details.Task.ID, Scope: "unassigned", AgentID: nil, Items: items,
		Watermarks: []TaskActivityWatermark{{Source: "task_events", Sequence: watermark}}, WatermarkCursor: watermarkToken,
		NextAfterCursor: nil, HasMoreAfter: false, NextCursor: nextHistory}
	if err := validateTaskActivityPageSize(page); err != nil {
		return TaskActivityPage{}, err
	}
	return page, nil
}

func (s *TaskService) getUnassignedTaskActivityAfter(ctx context.Context, principal identity.Principal, details TaskDetails,
	state taskActivityCursor, budget *taskActivityBudget) (TaskActivityPage, error) {
	target := details.Task.EventSequence
	resume := state.TaskResumeFrom
	offset := state.TaskOffset
	if state.Mode == "watermark" {
		resume = state.TaskWatermark + 1
		offset = 0
	}
	if state.Mode == "after" && state.TaskTarget >= 0 {
		target = state.TaskTarget
	}
	if resume < 0 || target < state.TaskWatermark {
		return TaskActivityPage{}, domain.InvalidArgument("after_cursor", "activity continuation cursor is out of range")
	}
	plans, scanned, complete, err := s.readTaskPlanActivity(ctx, principal, details, resume-1, target, "", budget)
	if err != nil {
		return TaskActivityPage{}, err
	}
	items := make([]TaskActivityRecord, 0, taskActivityPageItems)
	eligible := make([]taskActivityProjection, 0, len(plans))
	for _, record := range plans {
		if record.Record.AgentID == nil && record.Sequence >= resume && record.Sequence <= target {
			eligible = append(eligible, record)
		}
	}
	if offset > len(eligible) {
		offset = len(eligible)
	}
	end := offset + taskActivityPageItems
	if end > len(eligible) {
		end = len(eligible)
	}
	for _, record := range eligible[offset:end] {
		items = append(items, record.Record)
	}
	moreInScannedRange := end < len(eligible)
	var nextAfter *string
	watermark := state.TaskWatermark
	if moreInScannedRange {
		resume = state.TaskResumeFrom
	} else if complete {
		watermark = target
	} else {
		resume, end = scanned+1, 0
	}
	if !complete || moreInScannedRange {
		next := taskActivityCursor{Mode: "after", TaskWatermark: state.TaskWatermark, AgentWatermark: -1,
			TaskTarget: target, AgentTarget: -1, TaskDone: false, AgentDone: true,
			TaskResumeFrom: resume, TaskOffset: end}
		token, sealErr := s.sealTaskActivityCursor(principal.UserID, details.Task.ID, "unassigned", "", next)
		if sealErr != nil {
			return TaskActivityPage{}, sealErr
		}
		nextAfter = &token
	}
	watermarkToken, err := s.sealTaskActivityCursor(principal.UserID, details.Task.ID, "unassigned", "", taskActivityCursor{
		Mode: "watermark", TaskWatermark: watermark, AgentWatermark: -1,
	})
	if err != nil {
		return TaskActivityPage{}, err
	}
	page := TaskActivityPage{TaskID: details.Task.ID, Scope: "unassigned", Items: items,
		Watermarks: []TaskActivityWatermark{{Source: "task_events", Sequence: watermark}}, WatermarkCursor: watermarkToken,
		NextAfterCursor: nextAfter, HasMoreAfter: nextAfter != nil}
	if err := validateTaskActivityPageSize(page); err != nil {
		return TaskActivityPage{}, err
	}
	return page, nil
}

func (s *TaskService) getAgentTaskActivityPage(ctx context.Context, principal identity.Principal, details TaskDetails,
	agent *TaskAgentExecution, request TaskActivityRequest) (TaskActivityPage, error) {
	if agent == nil || !adminAgentCheckpointSessionID.MatchString(agent.ID) {
		return TaskActivityPage{}, domain.NewError(domain.CodeInvalidState, "task Agent identity is invalid")
	}
	budget := &taskActivityBudget{}
	checkpointHead, err := s.readTaskAgentActivityPage(ctx, principal, details, agent.ID, 0)
	if err != nil {
		return TaskActivityPage{}, err
	}
	if len(checkpointHead.Payload) > 0 {
		if !budget.consumeSegment(len(checkpointHead.Payload)) {
			budget.segments = taskActivityMaxSegments
		}
		if events, valid := decodeTaskActivityCheckpoint(checkpointHead, agent.ID); valid && !budget.consumeEventCount(len(events)) {
			budget.events = taskActivityMaxEvents
		}
	}
	agentWatermark := checkpointHead.Watermark
	taskWatermark := details.Task.EventSequence
	if taskWatermark < 0 {
		taskWatermark = 0
	}
	if request.AfterCursor != "" {
		state, openErr := s.openTaskActivityCursor(request.AfterCursor, principal.UserID, details.Task.ID, "agent", agent.ID)
		if openErr != nil || (state.Mode != "watermark" && state.Mode != "after") {
			return TaskActivityPage{}, domain.InvalidArgument("after_cursor", "activity continuation cursor is invalid")
		}
		return s.getAgentTaskActivityAfter(ctx, principal, details, *agent, state, budget, agentWatermark, taskWatermark)
	}

	if request.Cursor != "" {
		state, openErr := s.openTaskActivityCursor(request.Cursor, principal.UserID, details.Task.ID, "agent", agent.ID)
		if openErr != nil || state.Mode != "history" || state.TaskWatermark < 0 || state.AgentWatermark < -1 {
			return TaskActivityPage{}, domain.InvalidArgument("cursor", "activity history cursor is invalid")
		}
		taskWatermark, agentWatermark = state.TaskWatermark, state.AgentWatermark
		return s.getAgentTaskActivityHistory(ctx, principal, details, *agent, state, budget, taskWatermark, agentWatermark)
	}

	state := taskActivityCursor{Mode: "history", TaskWatermark: taskWatermark, AgentWatermark: agentWatermark,
		TaskBeforeSequence: taskWatermark + 1, AgentBeforeSequence: agentWatermark + 1, AgentBeforeIndex: math.MaxInt, Initial: true}
	return s.getAgentTaskActivityHistory(ctx, principal, details, *agent, state, budget, taskWatermark, agentWatermark)
}

func (s *TaskService) getAgentTaskActivityHistory(ctx context.Context, principal identity.Principal, details TaskDetails,
	agent TaskAgentExecution, state taskActivityCursor, budget *taskActivityBudget, taskWatermark, agentWatermark int64) (TaskActivityPage, error) {
	agentBeforeSeq, agentBeforeIndex := state.AgentBeforeSequence, state.AgentBeforeIndex
	if agentBeforeSeq < 0 && agentWatermark >= 0 && requestIsInitialHistory(state) {
		agentBeforeSeq, agentBeforeIndex = agentWatermark+1, math.MaxInt
	}
	checkpointRecords, checkpointBeforeSeq, checkpointBeforeIndex, checkpointHasOlder, agentScanned, agentComplete, err :=
		s.readTaskAgentActivityHistory(ctx, principal, details, agent, agentWatermark, agentBeforeSeq, agentBeforeIndex, budget)
	if err != nil {
		return TaskActivityPage{}, err
	}
	planBefore := state.TaskBeforeSequence
	var planPage []taskActivityProjection
	planBeforeNext := int64(-1)
	planHasOlder, taskComplete := false, true
	if planBefore < 0 && requestIsInitialHistory(state) {
		planBefore = taskWatermark + 1
	}
	if planBefore >= 1 {
		var err error
		planPage, planBeforeNext, planHasOlder, taskComplete, err = s.readTaskPlanActivityHistory(ctx, principal, details,
			taskWatermark, planBefore, agent.ID, budget)
		if err != nil {
			return TaskActivityPage{}, err
		}
	}
	if len(checkpointRecords) > taskActivityPageItems {
		checkpointRecords = checkpointRecords[len(checkpointRecords)-taskActivityPageItems:]
	}
	if !agentComplete && len(checkpointRecords) == 0 {
		gap := makeUnavailableTaskActivityRecord(details.Task.ID, &agent.ID, agent.DisplayName, agentScanned+1, 0,
			"Agent activity history unavailable", "agent_checkpoint")
		checkpointRecords = append(checkpointRecords, gap)
	}
	delegations := taskActivityDelegations(details, &agent)
	if requestIsInitialHistory(state) {
		delegations = truncateActivityRecords(delegations, taskActivityPageItems)
	}
	items := make([]TaskActivityRecord, 0, len(planPage)+len(checkpointRecords)+len(delegations))
	for _, record := range planPage {
		items = append(items, record.Record)
	}
	for _, record := range checkpointRecords {
		items = append(items, record.Record)
	}
	for _, record := range delegations {
		items = append(items, record.Record)
	}
	if len(items) > taskActivityMaxItems {
		items = items[:taskActivityMaxItems]
	}
	var nextCursor *string
	if planHasOlder || checkpointHasOlder || !taskComplete || !agentComplete {
		cursorState := taskActivityCursor{Mode: "history", TaskWatermark: taskWatermark, AgentWatermark: agentWatermark,
			TaskBeforeSequence: planBeforeNext, AgentBeforeSequence: checkpointBeforeSeq,
			AgentBeforeIndex: checkpointBeforeIndex}
		token, sealErr := s.sealTaskActivityCursor(principal.UserID, details.Task.ID, "agent", agent.ID, cursorState)
		if sealErr != nil {
			return TaskActivityPage{}, sealErr
		}
		nextCursor = &token
	}
	watermarkToken, err := s.sealTaskActivityCursor(principal.UserID, details.Task.ID, "agent", agent.ID, taskActivityCursor{
		Mode: "watermark", TaskWatermark: taskWatermark, AgentWatermark: agentWatermark,
	})
	if err != nil {
		return TaskActivityPage{}, err
	}
	page := TaskActivityPage{TaskID: details.Task.ID, AgentID: taskActivityStringPointer(agent.ID), Scope: "agent", Items: items,
		Watermarks: []TaskActivityWatermark{{Source: "agent_checkpoint", Sequence: agentWatermark},
			{Source: "task_events", Sequence: taskWatermark}}, WatermarkCursor: watermarkToken, NextCursor: nextCursor}
	if err := validateTaskActivityPageSize(page); err != nil {
		return TaskActivityPage{}, err
	}
	return page, nil
}

func (s *TaskService) getAgentTaskActivityAfter(ctx context.Context, principal identity.Principal, details TaskDetails,
	agent TaskAgentExecution, state taskActivityCursor, budget *taskActivityBudget, currentAgentWatermark, currentTaskWatermark int64) (TaskActivityPage, error) {
	if state.TaskWatermark < 0 || state.AgentWatermark < -1 {
		return TaskActivityPage{}, domain.InvalidArgument("after_cursor", "activity watermark is invalid")
	}
	if state.Mode == "watermark" {
		state.TaskTarget, state.AgentTarget = currentTaskWatermark, currentAgentWatermark
		state.TaskResumeFrom, state.AgentResumeFrom = state.TaskWatermark+1, state.AgentWatermark+1
		state.TaskDone, state.AgentDone = state.TaskResumeFrom > state.TaskTarget, state.AgentResumeFrom > state.AgentTarget
	} else {
		if state.TaskTarget < state.TaskWatermark || state.AgentTarget < state.AgentWatermark ||
			state.TaskResumeFrom < 0 || state.AgentResumeFrom < 0 || state.TaskOffset < 0 || state.AgentOffset < 0 {
			return TaskActivityPage{}, domain.InvalidArgument("after_cursor", "activity continuation range is invalid")
		}
	}

	var planRecords, agentRecords []taskActivityProjection
	var taskScanned, agentScanned int64
	taskComplete, agentComplete := state.TaskDone, state.AgentDone
	if !taskComplete {
		var err error
		planRecords, taskScanned, taskComplete, err = s.readTaskPlanActivity(ctx, principal, details,
			state.TaskResumeFrom-1, state.TaskTarget, agent.ID, budget)
		if err != nil {
			return TaskActivityPage{}, err
		}
	}
	if !agentComplete && budget.withinLimits() {
		var err error
		agentRecords, agentScanned, agentComplete, err = s.readTaskAgentActivityForward(ctx, principal, details,
			agent, state.AgentResumeFrom, state.AgentTarget, budget)
		if err != nil {
			return TaskActivityPage{}, err
		}
	}
	planRecords = filterActivityRange(planRecords, state.TaskResumeFrom, state.TaskTarget)
	agentRecords = filterActivityRange(agentRecords, state.AgentResumeFrom, state.AgentTarget)
	planItems, taskOffset, taskMore := pageActivityRecords(planRecords, state.TaskOffset, taskActivityPageItems)
	agentItems, agentOffset, agentMore := pageActivityRecords(agentRecords, state.AgentOffset, taskActivityPageItems)
	items := make([]TaskActivityRecord, 0, len(planItems)+len(agentItems))
	for _, record := range planItems {
		items = append(items, record.Record)
	}
	for _, record := range agentItems {
		items = append(items, record.Record)
	}
	if taskMore {
		state.TaskOffset = taskOffset
		state.TaskDone = false
	} else if taskComplete {
		state.TaskResumeFrom = state.TaskTarget + 1
		state.TaskOffset = 0
		state.TaskDone = true
	} else if taskScanned >= state.TaskResumeFrom {
		state.TaskResumeFrom, state.TaskOffset = taskScanned+1, 0
		state.TaskDone = false
	}
	if agentMore {
		state.AgentOffset = agentOffset
		state.AgentDone = false
	} else if agentComplete {
		state.AgentResumeFrom = state.AgentTarget + 1
		state.AgentOffset = 0
		state.AgentDone = true
	} else if agentScanned >= state.AgentResumeFrom {
		state.AgentResumeFrom, state.AgentOffset = agentScanned+1, 0
		state.AgentDone = false
	}
	// A budget stop leaves the source incomplete. The next request resumes at
	// the first unscanned event and the client merges records by stable ID.
	if !budget.withinLimits() {
		if !taskComplete && state.TaskResumeFrom <= state.TaskTarget {
			state.TaskDone = false
		}
		if !agentComplete && state.AgentResumeFrom <= state.AgentTarget {
			state.AgentDone = false
		}
	}
	hasMore := !state.TaskDone || !state.AgentDone || taskMore || agentMore
	var nextAfter *string
	watermarkTask, watermarkAgent := state.TaskWatermark, state.AgentWatermark
	if hasMore {
		state.Mode = "after"
		token, sealErr := s.sealTaskActivityCursor(principal.UserID, details.Task.ID, "agent", agent.ID, state)
		if sealErr != nil {
			return TaskActivityPage{}, sealErr
		}
		nextAfter = &token
	} else {
		watermarkTask, watermarkAgent = state.TaskTarget, state.AgentTarget
	}
	watermarkToken, err := s.sealTaskActivityCursor(principal.UserID, details.Task.ID, "agent", agent.ID, taskActivityCursor{
		Mode: "watermark", TaskWatermark: watermarkTask, AgentWatermark: watermarkAgent,
	})
	if err != nil {
		return TaskActivityPage{}, err
	}
	page := TaskActivityPage{TaskID: details.Task.ID, AgentID: taskActivityStringPointer(agent.ID), Scope: "agent", Items: items,
		Watermarks: []TaskActivityWatermark{{Source: "agent_checkpoint", Sequence: watermarkAgent},
			{Source: "task_events", Sequence: watermarkTask}}, WatermarkCursor: watermarkToken,
		NextAfterCursor: nextAfter, HasMoreAfter: hasMore}
	if err := validateTaskActivityPageSize(page); err != nil {
		return TaskActivityPage{}, err
	}
	return page, nil
}

func (s *TaskService) readTaskPlanActivity(ctx context.Context, principal identity.Principal, details TaskDetails,
	after, through int64, selectedAgentID string, budget *taskActivityBudget) ([]taskActivityProjection, int64, bool, error) {
	if after < 0 {
		after = 0
	}
	if through < after {
		return nil, after, true, nil
	}
	plans := make([]taskActivityProjection, 0)
	current := after
	lastScanned := after
	for current < through {
		if !budget.withinLimits() {
			plans = append(plans, makeUnavailableTaskActivityRecord(details.Task.ID, nil, "", lastScanned+1, 0,
				"Task plan history unavailable", "task-plan-gap"))
			return plans, lastScanned, false, nil
		}
		page, err := s.ListEvents(ctx, principal, details.Task.ID, current, maxEventPage)
		if err != nil {
			if domain.CodeOf(err) == domain.CodeEventCursorExpired {
				gap := makeUnavailableTaskActivityRecord(details.Task.ID, nil, "", current+1, 0,
					"Task plan history unavailable", "task_events")
				plans = append(plans, gap)
				return plans, current, false, nil
			}
			return nil, lastScanned, false, err
		}
		if len(page.Items) == 0 {
			if page.CurrentSequence >= current+1 && current < through {
				gap := makeUnavailableTaskActivityRecord(details.Task.ID, nil, "", current+1, 0,
					"Task event history unavailable", "task_events")
				plans = append(plans, gap)
				return plans, current, false, nil
			}
			return plans, current, true, nil
		}
		for _, event := range page.Items {
			if event.Sequence > through {
				break
			}
			if !budget.consumeEvent(len(event.Payload)) {
				plans = append(plans, makeUnavailableTaskActivityRecord(details.Task.ID, nil, "", lastScanned+1, 0,
					"Task plan history unavailable", "task-plan-gap"))
				return plans, lastScanned, false, nil
			}
			lastScanned = event.Sequence
			if isTaskActivityStepEvent(event.Type) {
				if record, include := s.taskStepActivityProjection(ctx, principal, details, event, selectedAgentID); include {
					plans = append(plans, record)
				}
				continue
			}
			if event.Type != "task.plan" {
				continue
			}
			record, sessionID, valid := taskPlanActivityProjection(details, event)
			if valid {
				if selectedAgentID != "" && sessionID == selectedAgentID {
					plans = append(plans, record)
				}
				continue
			}
			var eventIdentity taskActivityPlanEventIdentity
			_ = json.Unmarshal(event.Payload, &eventIdentity)
			agentID, sessionKnown := taskActivityKnownAgent(details, eventIdentity.Detail.AgentSessionID)
			if (selectedAgentID == "" && !sessionKnown) ||
				(selectedAgentID != "" && eventIdentity.Detail.AgentSessionID == selectedAgentID) {
				gap := makeUnavailableTaskActivityRecord(details.Task.ID, agentID, "", event.Sequence, 0,
					"Task plan unavailable", "task-plan-gap")
				plans = append(plans, gap)
			}
		}
		if len(page.Items) < int(maxEventPage) {
			complete := lastScanned >= through
			if !complete {
				plans = append(plans, makeUnavailableTaskActivityRecord(details.Task.ID, nil, "", lastScanned+1, 0,
					"Task plan history unavailable", "task-plan-gap"))
			}
			return plans, lastScanned, complete, nil
		}
		if lastScanned <= current {
			return plans, lastScanned, false, domain.NewError(domain.CodeInvalidState, "task activity event cursor did not advance")
		}
		current = lastScanned
	}
	return plans, lastScanned, lastScanned >= through, nil
}

// readTaskPlanActivityHistory walks Task events from the requested upper
// boundary toward older sequences. This makes an unfiltered page useful as a
// latest-activity page while keeping each request inside the shared read
// budget. The boundary returned here is exclusive for the next history page.
func (s *TaskService) readTaskPlanActivityHistory(ctx context.Context, principal identity.Principal, details TaskDetails,
	through, before int64, selectedAgentID string, budget *taskActivityBudget) ([]taskActivityProjection, int64, bool, bool, error) {
	if before < 0 || through < 1 {
		return nil, -1, false, true, nil
	}
	end := before - 1
	if end > through {
		end = through
	}
	plans := make([]taskActivityProjection, 0)
	for end >= 1 {
		start := end - maxEventPage + 1
		if start < 1 {
			start = 1
		}
		if !budget.withinLimits() {
			plans = append(plans, makeUnavailableTaskActivityRecord(details.Task.ID, nil, "", start, 0,
				"Task plan history unavailable", "task-plan-gap"))
			return taskActivityHistoryTail(plans, start, true, false)
		}
		page, err := s.ListEvents(ctx, principal, details.Task.ID, start-1, maxEventPage)
		if err != nil {
			if domain.CodeOf(err) == domain.CodeEventCursorExpired {
				plans = append(plans, makeUnavailableTaskActivityRecord(details.Task.ID, nil, "", start, 0,
					"Task plan history unavailable", "task-plan-gap"))
				return taskActivityHistoryTail(plans, start, true, false)
			}
			return nil, -1, false, false, err
		}
		if len(page.Items) == 0 {
			plans = append(plans, makeUnavailableTaskActivityRecord(details.Task.ID, nil, "", start, 0,
				"Task plan history unavailable", "task-plan-gap"))
			return taskActivityHistoryTail(plans, start, true, false)
		}
		pageItems := page.Items
		if len(pageItems) > 0 && pageItems[len(pageItems)-1].Sequence > end {
			filtered := make([]task.Event, 0, len(pageItems))
			for _, event := range pageItems {
				if event.Sequence <= end {
					filtered = append(filtered, event)
				}
			}
			pageItems = filtered
		}
		if len(pageItems) == 0 {
			plans = append(plans, makeUnavailableTaskActivityRecord(details.Task.ID, nil, "", start, 0,
				"Task plan history unavailable", "task-plan-gap"))
			return taskActivityHistoryTail(plans, start, true, false)
		}
		if pageItems[0].Sequence > start {
			plans = append(plans, makeUnavailableTaskActivityRecord(details.Task.ID, nil, "", start, 0,
				"Task plan history unavailable", "task-plan-gap"))
			return taskActivityHistoryTail(plans, start, true, false)
		}
		for index := len(pageItems) - 1; index >= 0; index-- {
			event := pageItems[index]
			if event.Sequence < start || event.Sequence > end {
				continue
			}
			if !budget.consumeEvent(len(event.Payload)) {
				plans = append(plans, makeUnavailableTaskActivityRecord(details.Task.ID, nil, "", event.Sequence, 0,
					"Task plan history unavailable", "task-plan-gap"))
				return taskActivityHistoryTail(plans, event.Sequence, true, false)
			}
			if isTaskActivityStepEvent(event.Type) {
				if record, include := s.taskStepActivityProjection(ctx, principal, details, event, selectedAgentID); include {
					plans = append(plans, record)
				}
				continue
			}
			if event.Type != "task.plan" {
				continue
			}
			record, sessionID, valid := taskPlanActivityProjection(details, event)
			if valid {
				if selectedAgentID != "" && sessionID == selectedAgentID {
					plans = append(plans, record)
				}
				continue
			}
			var eventIdentity taskActivityPlanEventIdentity
			_ = json.Unmarshal(event.Payload, &eventIdentity)
			agentID, sessionKnown := taskActivityKnownAgent(details, eventIdentity.Detail.AgentSessionID)
			if (selectedAgentID == "" && !sessionKnown) ||
				(selectedAgentID != "" && eventIdentity.Detail.AgentSessionID == selectedAgentID) {
				plans = append(plans, makeUnavailableTaskActivityRecord(details.Task.ID, agentID, "", event.Sequence, 0,
					"Task plan unavailable", "task-plan-gap"))
			}
		}
		if len(plans) > taskActivityPageItems {
			return taskActivityHistoryTail(plans, start, true, true)
		}
		if start == 1 {
			return taskActivityHistoryTail(plans, -1, false, true)
		}
		end = start - 1
	}
	return taskActivityHistoryTail(plans, -1, false, true)
}

func taskActivityHistoryTail(records []taskActivityProjection, boundary int64, hasOlder, complete bool) ([]taskActivityProjection, int64, bool, bool, error) {
	sort.Slice(records, func(i, j int) bool {
		if records[i].Sequence == records[j].Sequence {
			return records[i].Index < records[j].Index
		}
		return records[i].Sequence < records[j].Sequence
	})
	if len(records) > taskActivityPageItems {
		records = records[len(records)-taskActivityPageItems:]
		boundary = records[0].Sequence
		hasOlder = true
	}
	return records, boundary, hasOlder, complete, nil
}

func taskActivityKnownAgent(details TaskDetails, sessionID string) (*string, bool) {
	for index := range details.Agents {
		if details.Agents[index].ID == sessionID {
			return taskActivityStringPointer(sessionID), true
		}
	}
	return nil, false
}

func taskPlanActivityProjection(details TaskDetails, event task.Event) (taskActivityProjection, string, bool) {
	var eventIdentity taskActivityPlanEventIdentity
	if json.Unmarshal(event.Payload, &eventIdentity) != nil || eventIdentity.Detail.CallID == "" ||
		!adminAgentCheckpointSessionID.MatchString(eventIdentity.Detail.AgentSessionID) {
		return taskActivityProjection{}, "", false
	}
	if _, known := taskActivityKnownAgent(details, eventIdentity.Detail.AgentSessionID); !known {
		return taskActivityProjection{}, "", false
	}
	plan, err := ReadCloudDSHTaskPlanReceipt(event.Payload, details.Task.ID, details.Task.OwnerID,
		eventIdentity.Detail.AgentSessionID, eventIdentity.Detail.CallID)
	if err != nil || plan.TaskRevision != eventIdentity.TaskRevision || plan.Revision != eventIdentity.PlanRevision ||
		plan.Validate() != nil {
		return taskActivityProjection{}, "", false
	}
	identityValue := taskActivityRecordIdentity{Version: 1, TaskID: details.Task.ID, Source: "task-plan", AgentID: eventIdentity.Detail.AgentSessionID,
		Sequence: event.Sequence, Type: "plan"}
	id, ok := encodeTaskActivityRecordID(identityValue)
	if !ok {
		return taskActivityProjection{}, "", false
	}
	agentID := eventIdentity.Detail.AgentSessionID
	callID := eventIdentity.Detail.CallID
	version := plan.TaskRevision
	preview := clipTaskActivityText(plan.Goal, taskActivityPreviewBytes)
	createdAt := event.CreatedAt.UTC()
	content := formatTaskPlanActivity(plan)
	record := TaskActivityRecord{ID: id, AgentID: &agentID, TaskVersion: &version, Type: "plan", Title: "Task plan",
		Preview: optionalText(preview), Status: "completed", ContentState: "available", CreatedAt: &createdAt,
		CallID: &callID}
	return taskActivityProjection{Record: record, Source: "task_events", Content: content, Completeness: "complete",
		Sequence: event.Sequence, Identity: identityValue}, agentID, true
}

func (s *TaskService) taskStepActivityProjection(ctx context.Context, principal identity.Principal, details TaskDetails, event task.Event,
	selectedAgentID string) (taskActivityProjection, bool) {
	var eventIdentity taskActivityStepEventIdentity
	if json.Unmarshal(event.Payload, &eventIdentity) != nil || !domain.ValidStepID(eventIdentity.StepID) {
		return taskActivityProjection{}, false
	}
	var step *task.Step
	for index := range details.Steps {
		if details.Steps[index].ID == eventIdentity.StepID {
			if step != nil {
				return taskActivityProjection{}, false
			}
			step = &details.Steps[index]
		}
	}
	if step != nil && step.Kind != "tool" {
		return taskActivityProjection{}, false
	}
	if step == nil && eventIdentity.Kind != "tool" {
		return taskActivityProjection{}, false
	}
	var agent *TaskAgentExecution
	if step != nil {
		for index := range details.Agents {
			if details.Agents[index].ID == step.AgentSessionID {
				agent = &details.Agents[index]
				break
			}
		}
	}
	if selectedAgentID != "" {
		if agent == nil || agent.ID != selectedAgentID {
			return taskActivityProjection{}, false
		}
	} else if agent != nil {
		// Unassigned scope must not duplicate work already attributable to an Agent.
		return taskActivityProjection{}, false
	}
	if step == nil || agent == nil {
		return makeUnavailableTaskActivityRecord(details.Task.ID, nil, "", event.Sequence, 0,
			"Tool activity unavailable", "task_events"), true
	}
	if event.TaskID != details.Task.ID || eventIdentity.Kind != "tool" || eventIdentity.Sequence != step.Sequence ||
		!validTaskActivityStepStatus(eventIdentity.Status) || step.TaskID != details.Task.ID ||
		step.TaskRevision == nil || *step.TaskRevision < 0 || step.ToolName == "" ||
		len(step.ToolCallKey) > 256 || !ValidDSHModelToolCallID(step.ToolCallKey) ||
		cloudDSHHistoryCredentialPattern.MatchString(step.ToolCallKey) ||
		(eventIdentity.Detail.Tool != "" && eventIdentity.Detail.Tool != step.ToolName) ||
		(eventIdentity.Detail.CallID != "" && eventIdentity.Detail.CallID != step.ToolCallKey) {
		return makeUnavailableTaskActivityRecord(details.Task.ID, taskActivityStringPointer(agent.ID), agent.DisplayName,
			event.Sequence, 0, "Tool activity unavailable", "task_events"), true
	}
	identityValue := taskActivityRecordIdentity{Version: 1, TaskID: details.Task.ID, Source: "task-step", AgentID: agent.ID,
		Sequence: event.Sequence, Type: "tool_operation", StepID: step.ID, CallID: step.ToolCallKey,
		TaskRevision: taskActivityInt64Pointer(*step.TaskRevision)}
	id, ok := encodeTaskActivityRecordID(identityValue)
	if !ok {
		return makeUnavailableTaskActivityRecord(details.Task.ID, taskActivityStringPointer(agent.ID), agent.DisplayName,
			event.Sequence, 0, "Tool activity unavailable", "task_events"), true
	}
	evidenceState := taskActivityStepEvidenceState(*step, eventIdentity.Status)
	if step.ToolName == runtimeToolShellExec && details.Task.WorkspaceID != "" {
		visible, err := s.taskWorkspaceDetailVisible(ctx, principal, details.Task)
		if err != nil || !visible {
			evidenceState = "unavailable"
		}
	}
	outputCaptureState := s.taskActivityStepOutputCaptureState(ctx, principal, details, *step, eventIdentity.Status)
	createdAt := event.CreatedAt.UTC()
	eventSequence, eventIndex := event.Sequence, 0
	action := taskActivityToolAction(step.ToolName)
	preview := taskActivityStepPreview(action, eventIdentity.Status)
	record := TaskActivityRecord{ID: id, AgentID: taskActivityStringPointer(agent.ID), DisplayName: optionalText(agent.DisplayName),
		TaskVersion: taskActivityInt64Pointer(*step.TaskRevision), Type: "tool_operation", Title: action, Preview: &preview,
		Status: string(eventIdentity.Status), ContentState: evidenceState, EvidenceState: evidenceState,
		CreatedAt: &createdAt, StepID: taskActivityStringPointer(step.ID), CallID: taskActivityStringPointer(step.ToolCallKey),
		EventSequence: &eventSequence, EventIndex: &eventIndex}
	if step.ToolName == runtimeToolShellExec && step.Phase == "execute" {
		record.OutputCaptureState = outputCaptureState
	}
	return taskActivityProjection{Record: record, Source: "task_events", Completeness: evidenceState, Sequence: event.Sequence,
		Identity: identityValue}, true
}

func validTaskActivityStepStatus(status task.StepStatus) bool {
	switch status {
	case task.StepQueued, task.StepRunning, task.StepWaitingUser, task.StepSucceeded, task.StepFailed, task.StepCancelled, task.StepUnknown:
		return true
	default:
		return false
	}
}

func isTaskActivityStepEvent(eventType string) bool {
	switch eventType {
	case "task.step", "task.step_waiting_user", "task.waiting_user":
		return true
	default:
		return false
	}
}

func taskActivityStepEvidenceState(step task.Step, eventStatus task.StepStatus) string {
	if eventStatus == task.StepUnknown || eventStatus == task.StepCancelled || step.Status != eventStatus {
		return "unknown"
	}
	switch step.DetailState {
	case "available":
		return "available"
	case "expired":
		return "expired"
	case "not_recorded":
		return "not_recorded"
	case "restricted":
		return "unavailable"
	default:
		return "unknown"
	}
}

func (s *TaskService) taskActivityStepOutputCaptureState(ctx context.Context, principal identity.Principal, details TaskDetails,
	step task.Step, eventStatus task.StepStatus) string {
	if step.ToolName != runtimeToolShellExec || step.Phase != "execute" || step.TaskRevision == nil ||
		details.Task.CurrentRevision == nil || *step.TaskRevision != *details.Task.CurrentRevision ||
		(eventStatus != task.StepSucceeded && eventStatus != task.StepFailed) {
		return string(TaskStepOutputCaptureStateNotRecorded)
	}
	reader, ok := s.store.(TaskStepOutputCaptureStatusReader)
	if !ok {
		return string(TaskStepOutputCaptureStateNotRecorded)
	}
	status, err := reader.GetTaskStepOutputCaptureStatus(ctx, principal.UserID, details.Task.ID, step.ID)
	if err != nil {
		return "unknown"
	}
	if status.State == TaskStepOutputCaptureStateNotRecorded {
		return string(status.State)
	}
	if !taskStepOutputCaptureIdentityValid(status.Identity) ||
		status.Identity.OwnerID != details.Task.OwnerID || status.Identity.TaskID != details.Task.ID ||
		status.Identity.AuthorizationVersion != details.Task.Authorization.Version ||
		status.Identity.TaskRevision != *step.TaskRevision || status.Identity.WorkspaceID != details.Task.WorkspaceID ||
		status.Identity.StepID != step.ID || status.Identity.CallID != step.ToolCallKey {
		return "unknown"
	}
	if !status.ExpiresAt.After(time.Now().UTC()) {
		return "expired"
	}
	if status.State == TaskStepOutputCaptureStateComplete || validTaskStepOutputCaptureStatusRecord(status) {
		return string(status.State)
	}
	return "unknown"
}

func taskActivityToolAction(toolName string) string {
	switch toolName {
	case cloudDSHWebSearchToolName:
		return "Search public sources"
	case cloudDSHWebReadToolName:
		return "Read a public source"
	case cloudDSHWorkspaceListToolName:
		return "List Workspace files"
	case cloudDSHWorkspaceReadToolName, cloudDSHWorkspaceReadRangeToolName:
		return "Read Workspace files"
	case cloudDSHWorkspaceSearchToolName:
		return "Search Workspace files"
	case cloudDSHWorkspaceWriteToolName:
		return "Update Workspace files"
	case runtimeToolShellExec:
		return "Run a Workspace command"
	default:
		return "Use an Agent tool"
	}
}

func taskActivityStepPreview(action string, status task.StepStatus) string {
	switch status {
	case task.StepQueued:
		return action + " is queued."
	case task.StepRunning:
		return action + " is in progress."
	case task.StepWaitingUser:
		return action + " is waiting for user input."
	case task.StepSucceeded:
		return action + " completed."
	case task.StepFailed:
		return action + " failed."
	case task.StepCancelled:
		return action + " was cancelled."
	default:
		return action + " status is unknown."
	}
}

func formatTaskPlanActivity(plan task.Plan) string {
	var content strings.Builder
	content.WriteString(plan.Goal)
	if plan.Scope != "" {
		content.WriteString("\n\nScope: ")
		content.WriteString(plan.Scope)
	}
	if len(plan.Steps) > 0 {
		content.WriteString("\n\nSteps:")
		for index, step := range plan.Steps {
			fmt.Fprintf(&content, "\n%d. %s", index+1, step.Title)
			if step.Description != "" {
				content.WriteString(" — ")
				content.WriteString(step.Description)
			}
		}
	}
	return content.String()
}

func (s *TaskService) readTaskAgentActivityHistory(ctx context.Context, principal identity.Principal, details TaskDetails,
	agent TaskAgentExecution, watermark, beforeSequence int64, beforeIndex int, budget *taskActivityBudget) ([]taskActivityProjection,
	int64, int, bool, int64, bool, error) {
	if beforeSequence < 0 || watermark < 0 {
		return nil, -1, 0, false, -1, true, nil
	}
	readFrom := beforeSequence
	if watermark >= 0 && readFrom > watermark {
		readFrom = watermark
	}
	records := make([]taskActivityProjection, 0)
	completedTurns := make(map[int64]bool)
	lastReturnSeen := make(map[int64]bool)
	lastScanned := int64(-1)
	complete := true
	for readFrom >= 0 {
		if !budget.withinLimits() {
			complete = false
			break
		}
		page, err := s.readTaskAgentActivityPage(ctx, principal, details, agent.ID, readFrom)
		if err != nil {
			if domain.CodeOf(err) == domain.CodeNotFound || domain.CodeOf(err) == domain.CodeUnsupported {
				records = append(records, makeUnavailableTaskActivityRecord(details.Task.ID, &agent.ID, agent.DisplayName,
					readFrom, 0, "Agent activity unavailable", "agent_checkpoint"))
				return records, readFrom, 0, false, readFrom, true, nil
			}
			return nil, -1, 0, false, -1, false, err
		}
		if page.Coverage == AgentCheckpointCoverageEmpty {
			return records, -1, 0, false, lastScanned, true, nil
		}
		if page.Coverage == AgentCheckpointCoveragePartial && len(page.Payload) == 0 {
			gapSequence := readFrom
			if page.GapAt != nil {
				gapSequence = *page.GapAt
			}
			records = append(records, makeUnavailableTaskActivityRecord(details.Task.ID, &agent.ID, agent.DisplayName,
				gapSequence, 0, "Agent activity unavailable", "agent_checkpoint"))
			lastScanned = gapSequence
			readFrom = gapSequence - 1
			continue
		}
		if len(page.Payload) == 0 {
			break
		}
		if !budget.consumeSegment(len(page.Payload)) {
			complete = false
			break
		}
		events, valid := decodeTaskActivityCheckpoint(page, agent.ID)
		if !valid {
			records = append(records, makeUnavailableTaskActivityRecord(details.Task.ID, &agent.ID, agent.DisplayName,
				page.From, 0, "Agent activity segment unavailable", "agent_checkpoint"))
			lastScanned = page.From
			readFrom = page.From - 1
			continue
		}
		if !budget.consumeEventCount(len(events)) {
			complete = false
			break
		}
		pageRecords := projectTaskActivityCheckpointEvents(details.Task.ID, agent, events, page.CreatedAt,
			completedTurns, lastReturnSeen, true)
		if page.CreatedAt == nil {
			pageRecords = append(pageRecords, makeUnavailableTaskActivityRecord(details.Task.ID, &agent.ID, agent.DisplayName,
				page.From, 0, "Agent activity segment unavailable", "agent_checkpoint"))
		}
		for _, record := range pageRecords {
			if record.Sequence < beforeSequence || (record.Sequence == beforeSequence && record.Index < beforeIndex) {
				records = append(records, record)
			}
		}
		segmentFrom := events[0].Sequence
		lastScanned = segmentFrom
		readFrom = segmentFrom - 1
		if len(records) >= taskActivityPageItems+1 {
			break
		}
	}
	sort.Slice(records, func(i, j int) bool {
		if records[i].Sequence == records[j].Sequence {
			return records[i].Index < records[j].Index
		}
		return records[i].Sequence < records[j].Sequence
	})
	moreInSegment := len(records) > taskActivityPageItems
	if len(records) > taskActivityPageItems {
		records = records[len(records)-taskActivityPageItems:]
	}
	boundarySequence, boundaryIndex := int64(-1), 0
	if len(records) > 0 {
		boundarySequence, boundaryIndex = records[0].Sequence, records[0].Index
	}
	hasOlder := readFrom >= 0 || !complete || moreInSegment
	if !hasOlder {
		boundarySequence, boundaryIndex = -1, 0
	} else if boundarySequence < 0 {
		boundarySequence, boundaryIndex = lastScanned+1, 0
	}
	return records, boundarySequence, boundaryIndex, hasOlder, lastScanned, complete, nil
}

func (s *TaskService) readTaskAgentActivityForward(ctx context.Context, principal identity.Principal, details TaskDetails,
	agent TaskAgentExecution, from, through int64, budget *taskActivityBudget) ([]taskActivityProjection, int64, bool, error) {
	if from < 0 {
		from = 0
	}
	records := make([]taskActivityProjection, 0)
	lastScanned := from - 1
	completedTurns := make(map[int64]bool)
	lastReturnSeen := make(map[int64]bool)
	for readFrom := from; readFrom <= through; {
		if !budget.withinLimits() {
			return records, lastScanned, false, nil
		}
		page, err := s.readTaskAgentActivityPage(ctx, principal, details, agent.ID, readFrom)
		if err != nil {
			if domain.CodeOf(err) == domain.CodeNotFound || domain.CodeOf(err) == domain.CodeUnsupported {
				records = append(records, makeUnavailableTaskActivityRecord(details.Task.ID, &agent.ID, agent.DisplayName,
					readFrom, 0, "Agent activity unavailable", "agent_checkpoint"))
				return records, readFrom, true, nil
			}
			return nil, lastScanned, false, err
		}
		if page.Coverage == AgentCheckpointCoverageEmpty {
			return records, through, true, nil
		}
		if page.Coverage == AgentCheckpointCoveragePartial && len(page.Payload) == 0 {
			gapSequence := readFrom
			if page.GapAt != nil {
				gapSequence = *page.GapAt
			}
			records = append(records, makeUnavailableTaskActivityRecord(details.Task.ID, &agent.ID, agent.DisplayName,
				gapSequence, 0, "Agent activity unavailable", "agent_checkpoint"))
			lastScanned = gapSequence
			if page.ObservedFrom == nil || *page.ObservedFrom <= gapSequence || *page.ObservedFrom > through {
				return records, lastScanned, true, nil
			}
			readFrom = *page.ObservedFrom
			continue
		}
		if len(page.Payload) == 0 {
			return records, lastScanned, true, nil
		}
		if !budget.consumeSegment(len(page.Payload)) {
			return records, lastScanned, false, nil
		}
		events, valid := decodeTaskActivityCheckpoint(page, agent.ID)
		if !valid {
			records = append(records, makeUnavailableTaskActivityRecord(details.Task.ID, &agent.ID, agent.DisplayName,
				page.From, 0, "Agent activity segment unavailable", "agent_checkpoint"))
			lastScanned = page.Through
			readFrom = page.NextFrom
			continue
		}
		if !budget.consumeEventCount(len(events)) {
			return records, lastScanned, false, nil
		}
		pageRecords := projectTaskActivityCheckpointEvents(details.Task.ID, agent, events, page.CreatedAt,
			completedTurns, lastReturnSeen, true)
		if page.CreatedAt == nil {
			pageRecords = append(pageRecords, makeUnavailableTaskActivityRecord(details.Task.ID, &agent.ID, agent.DisplayName,
				page.From, 0, "Agent activity segment unavailable", "agent_checkpoint"))
		}
		for _, record := range pageRecords {
			if record.Sequence >= from && record.Sequence <= through {
				records = append(records, record)
			}
		}
		lastScanned = page.Through
		if page.Through >= through {
			return records, through, true, nil
		}
		if page.NextFrom <= readFrom || page.NextFrom <= page.Through {
			return records, lastScanned, false, domain.NewError(domain.CodeInvalidState, "Agent activity checkpoint cursor did not advance")
		}
		readFrom = page.NextFrom
	}
	return records, lastScanned, true, nil
}

func (s *TaskService) readTaskAgentActivityPage(ctx context.Context, principal identity.Principal, details TaskDetails,
	agentID string, from int64) (AgentCheckpointAdminPage, error) {
	return s.agentActivityHistory.ReadTaskPage(ctx, principal.UserID, details.Task.ID, details.Task.OwnerID, agentID, from)
}

func decodeTaskActivityCheckpoint(page AgentCheckpointAdminPage, sessionID string) ([]taskActivityCheckpointEvent, bool) {
	var envelope taskActivityCheckpointEnvelope
	if json.Unmarshal(page.Payload, &envelope) != nil || envelope.Header.ID != sessionID || envelope.FromSeq == nil ||
		*envelope.FromSeq < 0 || *envelope.FromSeq > page.From || page.Through < page.From || len(envelope.Events) == 0 ||
		page.Through-*envelope.FromSeq+1 != int64(len(envelope.Events)) {
		return nil, false
	}
	for index, event := range envelope.Events {
		if event.Sequence != *envelope.FromSeq+int64(index) || event.Type == "" || len(event.Data) == 0 || !json.Valid(event.Data) {
			return nil, false
		}
	}
	return envelope.Events, true
}

func projectTaskActivityCheckpointEvents(taskID string, agent TaskAgentExecution, events []taskActivityCheckpointEvent,
	createdAt *time.Time, completedTurns, lastReturnSeen map[int64]bool, reverse bool) []taskActivityProjection {
	if createdAt == nil {
		return nil
	}
	ordered := append([]taskActivityCheckpointEvent(nil), events...)
	if reverse {
		for left, right := 0, len(ordered)-1; left < right; left, right = left+1, right-1 {
			ordered[left], ordered[right] = ordered[right], ordered[left]
		}
	}
	for _, event := range ordered {
		if event.Type != "turn/end" {
			continue
		}
		var data taskActivityEventData
		if json.Unmarshal(event.Data, &data) == nil && data.Turn > 0 && data.Reason.Kind == "completed" {
			completedTurns[data.Turn] = true
		}
	}
	results := make([]taskActivityProjection, 0)
	for _, event := range ordered {
		if event.Type != "assistant/message" {
			continue
		}
		var data taskActivityEventData
		if json.Unmarshal(event.Data, &data) != nil || data.Message.Role != "assistant" {
			continue
		}
		isReturnMessage := agent.ParentID != "" && data.Turn > 0 && completedTurns[data.Turn] && !lastReturnSeen[data.Turn]
		if isReturnMessage {
			lastReturnSeen[data.Turn] = true
		}
		for index, block := range data.Message.Content {
			kind, content := "", block.Text
			switch block.Type {
			case "text":
				kind = "assistant_message"
			case "reasoning":
				if !strings.HasPrefix(content, TaskAgentActivityReasoningSummaryMarker) {
					// Provider reasoning is private unless Morde explicitly marks a
					// separate, user-facing summary for activity projection.
					continue
				}
				kind = "reasoning_summary"
				content = strings.TrimPrefix(content, TaskAgentActivityReasoningSummaryMarker)
			default:
				// Tool-call blocks, tool results and all unknown DSH content stay private.
				continue
			}
			if isReturnMessage && kind == "assistant_message" {
				kind = "return"
			}
			content = strings.TrimSpace(content)
			if content == "" || !utf8.ValidString(content) {
				continue
			}
			identityValue := taskActivityRecordIdentity{Version: 1, TaskID: taskID, Source: "checkpoint", AgentID: agent.ID,
				Sequence: event.Sequence, Index: index, Type: kind}
			id, ok := encodeTaskActivityRecordID(identityValue)
			if !ok {
				continue
			}
			agentID, displayName := agent.ID, clipTaskActivityText(agent.DisplayName, 120)
			version := agent.TaskRevision
			stepID := optionalValidStepID(agent.StepID)
			created := createdAt.UTC()
			status := "completed"
			title := taskActivityTitle(kind)
			var callID *string
			if kind == "return" && agent.SpawnKey != "" {
				callID = taskActivityStringPointer(clipTaskActivityText(agent.SpawnKey, 256))
			}
			record := TaskActivityRecord{ID: id, AgentID: &agentID, DisplayName: optionalText(displayName),
				TaskVersion: &version, Type: kind, Title: title, Preview: optionalText(clipTaskActivityText(content, taskActivityPreviewBytes)),
				Status: status, ContentState: "available", CreatedAt: &created, StepID: stepID, CallID: callID,
				EventSequence: taskActivityInt64Pointer(event.Sequence), EventIndex: taskActivityIntPointer(index)}
			results = append(results, taskActivityProjection{Record: record, Source: "agent_checkpoint", Content: content,
				Completeness: "complete", Sequence: event.Sequence, Index: index, Identity: identityValue})
		}
	}
	if reverse {
		// Caller sorts using the stable DSH session sequence and block index.
		sort.Slice(results, func(i, j int) bool {
			if results[i].Sequence == results[j].Sequence {
				return results[i].Index > results[j].Index
			}
			return results[i].Sequence > results[j].Sequence
		})
	}
	return results
}

func taskActivityDelegations(details TaskDetails, parent *TaskAgentExecution) []taskActivityProjection {
	if parent == nil {
		return nil
	}
	results := make([]taskActivityProjection, 0)
	for _, child := range details.Agents {
		if child.ParentID != parent.ID || !adminAgentCheckpointSessionID.MatchString(child.ID) {
			continue
		}
		identityValue := taskActivityRecordIdentity{Version: 1, TaskID: details.Task.ID, Source: "delegation", AgentID: parent.ID,
			RelatedAgentID: child.ID, Type: "delegation"}
		id, ok := encodeTaskActivityRecordID(identityValue)
		if !ok {
			continue
		}
		parentID, parentName := parent.ID, clipTaskActivityText(parent.DisplayName, 120)
		version := child.TaskRevision
		status := child.Status
		if status == "" {
			status = "unknown"
		}
		status = clipTaskActivityText(status, 80)
		var preview *string
		if child.DisplayName != "" {
			preview = optionalText(clipTaskActivityText(child.DisplayName, taskActivityPreviewBytes))
		}
		record := TaskActivityRecord{ID: id, AgentID: &parentID, DisplayName: optionalText(parentName), TaskVersion: &version,
			Type: "delegation", Title: "Delegated task", Preview: preview, Status: status, ContentState: "unavailable",
			StepID: optionalValidStepID(child.StepID), CallID: optionalText(clipTaskActivityText(child.SpawnKey, 256))}
		results = append(results, taskActivityProjection{Record: record, Source: "agent_session", Completeness: "unavailable",
			Identity: identityValue})
	}
	sort.Slice(results, func(i, j int) bool { return results[i].Identity.RelatedAgentID < results[j].Identity.RelatedAgentID })
	return results
}

func makeUnavailableTaskActivityRecord(taskID string, agentID *string, displayName string, sequence int64, index int,
	title, source string) taskActivityProjection {
	agent := ""
	if agentID != nil {
		agent = *agentID
	}
	identityValue := taskActivityRecordIdentity{Version: 1, TaskID: taskID, Source: source, AgentID: agent,
		Sequence: sequence, Index: index, Type: "unavailable"}
	id, _ := encodeTaskActivityRecordID(identityValue)
	eventSequence, eventIndex := optionalSequence(sequence), optionalIndex(index)
	if source == "task_events" || source == "task-plan" || source == "task-plan-gap" {
		eventSequence, eventIndex = nil, nil
	}
	return taskActivityProjection{Record: TaskActivityRecord{ID: id, AgentID: cloneString(agentID),
		DisplayName: optionalText(displayName), Type: "unavailable", Title: title, Status: "unknown", ContentState: "unavailable",
		EventSequence: eventSequence, EventIndex: eventIndex},
		Source: source, Completeness: "unavailable", Sequence: sequence, Index: index, Identity: identityValue}
}

func (s *TaskService) readTaskActivityContent(ctx context.Context, principal identity.Principal, details TaskDetails,
	identityValue taskActivityRecordIdentity, agent *TaskAgentExecution, offset int, cursorState taskActivityCursor) (TaskActivityContentPage, error) {
	if identityValue.Source == "delegation" || identityValue.Source == "unavailable" ||
		identityValue.Source == "task-plan-gap" || identityValue.Type == "unavailable" {
		return unavailableTaskActivityContent(encodeTaskActivityRecordIDMust(identityValue), identityValue.Source), nil
	}
	var source string
	var content string
	completeState := "complete"
	var watermark int64
	switch identityValue.Source {
	case "task-step":
		source = "task_events"
		if identityValue.Sequence < 1 || identityValue.AgentID == "" || agent == nil || agent.ID != identityValue.AgentID ||
			!domain.ValidStepID(identityValue.StepID) || !ValidDSHModelToolCallID(identityValue.CallID) ||
			identityValue.TaskRevision == nil || *identityValue.TaskRevision < 0 {
			return unavailableTaskActivityContent(encodeTaskActivityRecordIDMust(identityValue), source), nil
		}
		page, err := s.ListEvents(ctx, principal, details.Task.ID, identityValue.Sequence-1, 1)
		if err != nil || len(page.Items) != 1 || page.Items[0].Sequence != identityValue.Sequence ||
			!isTaskActivityStepEvent(page.Items[0].Type) {
			return unavailableTaskActivityContent(encodeTaskActivityRecordIDMust(identityValue), source), nil
		}
		projected, include := s.taskStepActivityProjection(ctx, principal, details, page.Items[0], identityValue.AgentID)
		if !include || projected.Identity.Source != "task-step" || projected.Identity.StepID != identityValue.StepID ||
			projected.Identity.CallID != identityValue.CallID || projected.Identity.TaskRevision == nil ||
			*projected.Identity.TaskRevision != *identityValue.TaskRevision || projected.Identity.Type != identityValue.Type {
			return unavailableTaskActivityContent(encodeTaskActivityRecordIDMust(identityValue), source), nil
		}
		switch projected.Record.EvidenceState {
		case "expired":
			return taskActivityContentUnavailableState(identityValue, source, "expired"), nil
		case "not_recorded":
			return taskActivityContentUnavailableState(identityValue, source, "not_recorded"), nil
		case "unavailable", "unknown":
			return unavailableTaskActivityContent(encodeTaskActivityRecordIDMust(identityValue), source), nil
		}
		detail, detailErr := s.GetStepDetail(ctx, principal, details.Task.ID, identityValue.StepID)
		if detailErr != nil {
			if domain.CodeOf(detailErr) == domain.CodeForbidden || domain.CodeOf(detailErr) == domain.CodeNotFound {
				return unavailableTaskActivityContent(encodeTaskActivityRecordIDMust(identityValue), source), nil
			}
			return TaskActivityContentPage{}, detailErr
		}
		if detail.DetailState == "expired" {
			return taskActivityContentUnavailableState(identityValue, source, "expired"), nil
		}
		if detail.DetailState != "available" || detail.EventSequence != identityValue.Sequence || detail.ToolName == "" {
			state := detail.DetailState
			if state != "not_recorded" && state != "restricted" {
				state = "unavailable"
			}
			return taskActivityContentUnavailableState(identityValue, source, state), nil
		}
		encoded, err := json.Marshal(struct {
			TaskID             string         `json:"task_id"`
			TaskRevision       int64          `json:"task_revision"`
			AgentID            string         `json:"agent_id"`
			StepID             string         `json:"step_id"`
			CallID             string         `json:"call_id"`
			Status             string         `json:"status"`
			EvidenceState      string         `json:"evidence_state"`
			OutputCaptureState string         `json:"output_capture_state,omitempty"`
			Detail             TaskStepDetail `json:"detail"`
		}{TaskID: details.Task.ID, TaskRevision: *identityValue.TaskRevision, AgentID: identityValue.AgentID,
			StepID: identityValue.StepID, CallID: identityValue.CallID, Status: projected.Record.Status,
			EvidenceState: projected.Record.EvidenceState, OutputCaptureState: projected.Record.OutputCaptureState,
			Detail: detail})
		if err != nil {
			return TaskActivityContentPage{}, domain.NewError(domain.CodeInternal, "could not encode task step activity detail")
		}
		content = string(encoded)
		if detail.Truncated {
			completeState = "truncated"
		}
		watermark = page.CurrentSequence
	case "task-plan":
		source = "task_events"
		if identityValue.Sequence < 1 || identityValue.AgentID == "" || agent == nil {
			return unavailableTaskActivityContent(encodeTaskActivityRecordIDMust(identityValue), source), nil
		}
		page, err := s.ListEvents(ctx, principal, details.Task.ID, identityValue.Sequence-1, 1)
		if err != nil || len(page.Items) != 1 || page.Items[0].Sequence != identityValue.Sequence || page.Items[0].Type != "task.plan" {
			return unavailableTaskActivityContent(encodeTaskActivityRecordIDMust(identityValue), source), nil
		}
		var eventIdentity taskActivityPlanEventIdentity
		if json.Unmarshal(page.Items[0].Payload, &eventIdentity) != nil || eventIdentity.Detail.AgentSessionID != identityValue.AgentID {
			return unavailableTaskActivityContent(encodeTaskActivityRecordIDMust(identityValue), source), nil
		}
		plan, err := ReadCloudDSHTaskPlanReceipt(page.Items[0].Payload, details.Task.ID, details.Task.OwnerID,
			eventIdentity.Detail.AgentSessionID, eventIdentity.Detail.CallID)
		if err != nil || plan.Revision != eventIdentity.PlanRevision || plan.TaskRevision != eventIdentity.TaskRevision {
			return unavailableTaskActivityContent(encodeTaskActivityRecordIDMust(identityValue), source), nil
		}
		content = formatTaskPlanActivity(plan)
		watermark = page.CurrentSequence
	case "checkpoint":
		source = "agent_checkpoint"
		if agent == nil || agent.ID != identityValue.AgentID || identityValue.Sequence < 0 {
			return unavailableTaskActivityContent(encodeTaskActivityRecordIDMust(identityValue), source), nil
		}
		page, err := s.readTaskAgentActivityPage(ctx, principal, details, agent.ID, identityValue.Sequence)
		if err != nil || len(page.Payload) == 0 || page.From > identityValue.Sequence || page.Through < identityValue.Sequence {
			return unavailableTaskActivityContent(encodeTaskActivityRecordIDMust(identityValue), source), nil
		}
		events, valid := decodeTaskActivityCheckpoint(page, agent.ID)
		if !valid {
			return unavailableTaskActivityContent(encodeTaskActivityRecordIDMust(identityValue), source), nil
		}
		completedTurns, lastReturnSeen := make(map[int64]bool), make(map[int64]bool)
		projected := projectTaskActivityCheckpointEvents(details.Task.ID, *agent, events, page.CreatedAt,
			completedTurns, lastReturnSeen, true)
		for _, candidate := range projected {
			if candidate.Sequence == identityValue.Sequence && candidate.Index == identityValue.Index &&
				candidate.Record.Type == identityValue.Type {
				content = candidate.Content
				break
			}
		}
		if content == "" {
			return unavailableTaskActivityContent(encodeTaskActivityRecordIDMust(identityValue), source), nil
		}
		watermark = page.Watermark
	default:
		return unavailableTaskActivityContent(encodeTaskActivityRecordIDMust(identityValue), "unavailable"), nil
	}
	if !utf8.ValidString(content) || offset < 0 || offset > len(content) || (offset < len(content) && !utf8.RuneStart(content[offset])) {
		return TaskActivityContentPage{}, domain.InvalidArgument("cursor", "activity content offset is invalid")
	}
	end := offset + taskActivityContentBytes
	if end > len(content) {
		end = len(content)
	} else {
		for end < len(content) && end > offset && !utf8.RuneStart(content[end]) {
			end--
		}
	}
	for {
		chunk := content[offset:end]
		var next *string
		if end < len(content) {
			cursorState = taskActivityCursor{Mode: "content", TaskWatermark: details.Task.EventSequence, AgentWatermark: watermark,
				RecordID: encodeTaskActivityRecordIDMust(identityValue), ContentOffset: end}
			token, err := s.sealTaskActivityCursor(principal.UserID, details.Task.ID, activityScopeForIdentity(identityValue), identityValue.AgentID, cursorState)
			if err != nil {
				return TaskActivityContentPage{}, err
			}
			next = &token
		}
		completeness := completeState
		if next != nil {
			completeness = "partial"
		}
		page := TaskActivityContentPage{ID: encodeTaskActivityRecordIDMust(identityValue), Source: source,
			Completeness: completeness, Content: &chunk, NextCursor: next}
		encoded, err := json.Marshal(page)
		if err != nil {
			return TaskActivityContentPage{}, domain.NewError(domain.CodeInternal, "could not encode task activity content")
		}
		if len(encoded) <= taskActivityPageBytes {
			return page, nil
		}
		if end <= offset+1 {
			return TaskActivityContentPage{}, domain.NewError(domain.CodeResultTooLarge, "task activity content page exceeds the response size limit")
		}
		end = offset + (end-offset)/2
		for end > offset && !utf8.RuneStart(content[end]) {
			end--
		}
	}
}

func unavailableTaskActivityContent(recordID, source string) TaskActivityContentPage {
	return TaskActivityContentPage{ID: recordID, Source: source, Completeness: "unavailable"}
}

func taskActivityContentUnavailableState(identityValue taskActivityRecordIdentity, source, state string) TaskActivityContentPage {
	if state == "" || state == "restricted" {
		state = "unavailable"
	}
	return TaskActivityContentPage{ID: encodeTaskActivityRecordIDMust(identityValue), Source: source, Completeness: state}
}

func activityDetailSource(identitySource string) string {
	switch identitySource {
	case "checkpoint", "agent_checkpoint":
		return "agent_checkpoint"
	case "task-plan", "task-plan-gap", "task-step", "task_events":
		return "task_events"
	case "delegation":
		return "agent_session"
	default:
		return "unavailable"
	}
}

func (s *TaskService) sealTaskActivityCursor(actorID, taskID, scope, agentID string, value taskActivityCursor) (string, error) {
	value.Version, value.ActorID, value.TaskID, value.Scope, value.AgentID = 1, actorID, taskID, scope, agentID
	encoded, err := json.Marshal(value)
	if err != nil {
		return "", domain.NewError(domain.CodeInternal, "could not encode task activity cursor")
	}
	sealed, err := s.agentActivityHistory.sealer.SealWithAAD(encoded, taskActivityCursorAAD(actorID, taskID, scope, agentID))
	if err != nil {
		return "", domain.NewError(domain.CodeInternal, "could not protect task activity cursor")
	}
	return base64.RawURLEncoding.EncodeToString(sealed), nil
}

func (s *TaskService) openTaskActivityCursor(token, actorID, taskID, scope, agentID string) (taskActivityCursor, error) {
	if len(token) == 0 || len(token) > taskActivityMaxCursorSize || s.agentActivityHistory == nil || s.agentActivityHistory.sealer == nil {
		return taskActivityCursor{}, errors.New("activity cursor is invalid")
	}
	ciphertext, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return taskActivityCursor{}, errors.New("activity cursor is invalid")
	}
	plain, err := s.agentActivityHistory.sealer.OpenWithAAD(ciphertext, taskActivityCursorAAD(actorID, taskID, scope, agentID))
	if err != nil {
		return taskActivityCursor{}, errors.New("activity cursor is invalid")
	}
	var value taskActivityCursor
	decoder := json.NewDecoder(strings.NewReader(string(plain)))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&value) != nil || value.Version != 1 || value.ActorID != actorID || value.TaskID != taskID ||
		value.Scope != scope || value.AgentID != agentID {
		return taskActivityCursor{}, errors.New("activity cursor is invalid")
	}
	return value, nil
}

func taskActivityCursorAAD(actorID, taskID, scope, agentID string) []byte {
	return []byte(taskActivityCursorPrefix + actorID + "\n" + taskID + "\n" + scope + "\n" + agentID)
}

func encodeTaskActivityRecordID(value taskActivityRecordIdentity) (string, bool) {
	value.Version = 1
	encoded, err := json.Marshal(value)
	if err != nil || len(encoded) > 1024 {
		return "", false
	}
	return "act1_" + base64.RawURLEncoding.EncodeToString(encoded), true
}

func encodeTaskActivityRecordIDMust(value taskActivityRecordIdentity) string {
	id, _ := encodeTaskActivityRecordID(value)
	return id
}

func decodeTaskActivityRecordID(id string) (taskActivityRecordIdentity, bool) {
	if !strings.HasPrefix(id, "act1_") || len(id) > 2048 {
		return taskActivityRecordIdentity{}, false
	}
	encoded, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(id, "act1_"))
	if err != nil || len(encoded) > 1024 {
		return taskActivityRecordIdentity{}, false
	}
	var value taskActivityRecordIdentity
	decoder := json.NewDecoder(strings.NewReader(string(encoded)))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&value) != nil || value.Version != 1 || value.TaskID == "" || value.Sequence < 0 || value.Index < 0 || value.Type == "" {
		return taskActivityRecordIdentity{}, false
	}
	switch value.Source {
	case "checkpoint", "task-plan", "task-plan-gap", "task-step", "delegation", "unavailable", "agent_checkpoint", "task_events":
		if value.Source == "task-step" && (value.Sequence < 1 || value.Index != 0 || value.Type != "tool_operation" || !domain.ValidStepID(value.StepID) ||
			!ValidDSHModelToolCallID(value.CallID) || value.TaskRevision == nil || *value.TaskRevision < 0) {
			return taskActivityRecordIdentity{}, false
		}
		return value, true
	default:
		return taskActivityRecordIdentity{}, false
	}
}

func taskActivityTitle(kind string) string {
	switch kind {
	case "assistant_message":
		return "Assistant message"
	case "reasoning_summary":
		return "Reasoning summary"
	case "return":
		return "Returned result"
	case "plan":
		return "Task plan"
	case "tool_operation":
		return "Agent tool operation"
	case "delegation":
		return "Delegated task"
	default:
		return "Activity unavailable"
	}
}

func (b *taskActivityBudget) withinLimits() bool {
	return b.segments < taskActivityMaxSegments && b.events < taskActivityMaxEvents && b.bytes < taskActivityMaxReadBytes
}

func (b *taskActivityBudget) consumeSegment(size int) bool {
	if b.segments+1 > taskActivityMaxSegments || b.bytes+size > taskActivityMaxReadBytes {
		return false
	}
	b.segments++
	b.bytes += size
	return true
}

func (b *taskActivityBudget) consumeEventCount(count int) bool {
	if b.events+count > taskActivityMaxEvents {
		return false
	}
	b.events += count
	return true
}

func (b *taskActivityBudget) consumeEvent(size int) bool {
	if !b.withinLimits() || b.events+1 > taskActivityMaxEvents || b.bytes+size > taskActivityMaxReadBytes {
		return false
	}
	b.events++
	b.bytes += size
	return true
}

func filterActivityRange(records []taskActivityProjection, from, through int64) []taskActivityProjection {
	filtered := make([]taskActivityProjection, 0, len(records))
	for _, record := range records {
		if record.Sequence >= from && record.Sequence <= through {
			filtered = append(filtered, record)
		}
	}
	return filtered
}

func pageActivityRecords(records []taskActivityProjection, offset, limit int) ([]taskActivityProjection, int, bool) {
	if offset < 0 {
		offset = 0
	}
	if offset > len(records) {
		offset = len(records)
	}
	end := offset + limit
	if end > len(records) {
		end = len(records)
	}
	return records[offset:end], end, end < len(records)
}

func truncateActivityRecords(records []taskActivityProjection, limit int) []taskActivityProjection {
	if len(records) > limit {
		return records[:limit]
	}
	return records
}

func requestIsInitialHistory(value taskActivityCursor) bool { return value.Initial }

func validateTaskActivityPageSize(page TaskActivityPage) error {
	if len(page.Items) > taskActivityMaxItems {
		return domain.NewError(domain.CodeResultTooLarge, "task activity page exceeds the item limit")
	}
	encoded, err := json.Marshal(page)
	if err != nil || len(encoded) > taskActivityPageBytes {
		return domain.NewError(domain.CodeResultTooLarge, "task activity page exceeds the response size limit")
	}
	return nil
}

func clipTaskActivityText(value string, maximum int) string {
	value = strings.TrimSpace(value)
	if len(value) <= maximum {
		return value
	}
	end := maximum
	for end > 0 && !utf8.RuneStart(value[end]) {
		end--
	}
	return value[:end] + "…"
}

func optionalValidStepID(value string) *string {
	if !domain.ValidStepID(value) {
		return nil
	}
	return &value
}

func optionalText(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

func optionalSequence(value int64) *int64 {
	if value < 0 {
		return nil
	}
	return &value
}

func optionalIndex(value int) *int {
	if value < 0 {
		return nil
	}
	return &value
}

func taskActivityStringPointer(value string) *string { return &value }
func taskActivityInt64Pointer(value int64) *int64    { return &value }
func taskActivityIntPointer(value int) *int          { return &value }

func cloneString(value *string) *string {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
}

func activityScopeForIdentity(value taskActivityRecordIdentity) string {
	if value.AgentID == "" {
		return "unassigned"
	}
	return "agent"
}
