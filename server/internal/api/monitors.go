package api

import (
	"context"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/monitor"
	"morde/server/internal/domain/task"
)

type monitorRoutesService interface {
	Create(context.Context, string, app.CreateMonitorCommand, string) (monitor.Record, bool, error)
	Get(context.Context, string, string) (monitor.Record, error)
	List(context.Context, string, monitor.Status, app.PageRequest) (app.MonitorPage, error)
	Control(context.Context, string, string, monitor.ControlAction, int64, string) (monitor.Record, error)
	ObservationHistory(context.Context, string, string, int32) ([]monitor.Observation, error)
}

const monitorConfigBodyLimit int64 = 64 << 10

type monitorTargetRequest struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
}

type monitorFileBaselineRequest struct {
	Exists    bool   `json:"exists"`
	SHA256Hex string `json:"sha256_hex,omitempty"`
}

type monitorFileConditionRequest struct {
	Root      monitorTargetRequest        `json:"root"`
	Path      string                      `json:"path"`
	Predicate string                      `json:"predicate"`
	Baseline  *monitorFileBaselineRequest `json:"baseline,omitempty"`
}

type monitorProcessConditionRequest struct {
	Target        monitorTargetRequest `json:"target"`
	PID           int64                `json:"pid"`
	StartIdentity string               `json:"start_identity"`
	Predicate     string               `json:"predicate"`
}

type monitorWebConditionRequest struct {
	URL       string `json:"url"`
	Text      string `json:"text"`
	Predicate string `json:"predicate"`
}

type monitorTaskConditionRequest struct {
	TaskID             string `json:"task_id"`
	TaskRevision       int64  `json:"task_revision"`
	Subject            string `json:"subject"`
	AgentSessionID     string `json:"agent_session_id,omitempty"`
	ExpectedTaskState  string `json:"expected_task_state,omitempty"`
	ExpectedAgentState string `json:"expected_agent_state,omitempty"`
}

type monitorConditionRequest struct {
	Kind    string                          `json:"kind"`
	File    *monitorFileConditionRequest    `json:"file,omitempty"`
	Process *monitorProcessConditionRequest `json:"process,omitempty"`
	Web     *monitorWebConditionRequest     `json:"web,omitempty"`
	Task    *monitorTaskConditionRequest    `json:"task,omitempty"`
}

type monitorPolicyRequest struct {
	Mode                 string    `json:"mode"`
	CheckIntervalSeconds int64     `json:"check_interval_seconds,omitempty"`
	ExpiresAt            time.Time `json:"expires_at"`
}

type monitorActionRequest struct {
	Kind           string `json:"kind"`
	ConversationID string `json:"conversation_id,omitempty"`
	TaskID         string `json:"task_id,omitempty"`
	TaskRevision   int64  `json:"task_revision,omitempty"`
	WaitSequence   int64  `json:"wait_sequence,omitempty"`
	EventType      string `json:"event_type,omitempty"`
	Objective      string `json:"objective,omitempty"`
}

type createMonitorRequest struct {
	ConversationID string                  `json:"conversation_id"`
	Condition      monitorConditionRequest `json:"condition"`
	Policy         monitorPolicyRequest    `json:"policy"`
	Action         monitorActionRequest    `json:"action"`
}

type monitorActionControlRequest struct {
	Action          string `json:"action"`
	ExpectedVersion *int64 `json:"expected_version"`
}

type monitorEvidenceResponse struct {
	StateCode         string `json:"state_code,omitempty"`
	TargetRevision    int64  `json:"target_revision,omitempty"`
	ElapsedMillis     int64  `json:"elapsed_millis,omitempty"`
	ResponseTruncated bool   `json:"response_truncated,omitempty"`
}

type monitorObservationResponse struct {
	Outcome   string                  `json:"outcome"`
	Reason    string                  `json:"reason,omitempty"`
	Evidence  monitorEvidenceResponse `json:"evidence"`
	CheckedAt time.Time               `json:"checked_at"`
}

type monitorRecordResponse struct {
	ID              string                      `json:"id"`
	ConversationID  string                      `json:"conversation_id"`
	Status          string                      `json:"status"`
	Condition       monitorConditionRequest     `json:"condition"`
	Policy          monitorPolicyRequest        `json:"policy"`
	Action          monitorActionRequest        `json:"action"`
	Version         int64                       `json:"version"`
	Generation      int64                       `json:"generation"`
	NextCheckAt     *time.Time                  `json:"next_check_at,omitempty"`
	LastObservation *monitorObservationResponse `json:"last_observation,omitempty"`
	CreatedAt       time.Time                   `json:"created_at"`
	UpdatedAt       time.Time                   `json:"updated_at"`
}

// RegisterMonitorRoutes mounts owner-scoped condition monitor management.
func RegisterMonitorRoutes(group *gin.RouterGroup, service monitorRoutesService) {
	group.POST("/monitors", func(c *gin.Context) {
		principal, ok := monitorPrincipal(c, identity.ScopeTaskSubmit)
		if !ok {
			return
		}
		if service == nil {
			serviceUnavailable(c)
			return
		}
		var request createMonitorRequest
		if !decodeMonitorJSON(c, &request) {
			return
		}
		condition, err := monitorConditionFromRequest(request.Condition)
		if err != nil {
			writeError(c, err)
			return
		}
		if request.Policy.CheckIntervalSeconds < 0 || request.Policy.CheckIntervalSeconds > int64((24*time.Hour)/time.Second) {
			writeError(c, domain.InvalidArgument("check_interval_seconds", "monitor check interval is out of range"))
			return
		}
		key, ok := requiredIdempotencyKey(c)
		if !ok {
			return
		}
		record, replayed, err := service.Create(c.Request.Context(), principal.UserID, app.CreateMonitorCommand{
			ConversationID: request.ConversationID, Condition: condition,
			Policy: monitor.Policy{Mode: monitor.Mode(request.Policy.Mode),
				CheckInterval: time.Duration(request.Policy.CheckIntervalSeconds) * time.Second, ExpiresAt: request.Policy.ExpiresAt},
			Action: monitor.Action{Kind: monitor.ActionKind(request.Action.Kind), ConversationID: request.Action.ConversationID,
				TaskID: request.Action.TaskID, TaskRevision: request.Action.TaskRevision, WaitSequence: request.Action.WaitSequence,
				EventType: request.Action.EventType, Objective: request.Action.Objective},
		}, key)
		if err != nil {
			writeError(c, err)
			return
		}
		status := http.StatusCreated
		if replayed {
			status = http.StatusOK
		}
		c.Header("Cache-Control", "no-store")
		c.JSON(status, monitorRecordToResponse(record))
	})

	group.GET("/monitors", func(c *gin.Context) {
		principal, ok := monitorPrincipal(c, identity.ScopeTaskRead)
		if !ok {
			return
		}
		if service == nil {
			serviceUnavailable(c)
			return
		}
		statusText, ok := singleQuery(c, "status")
		if !ok {
			return
		}
		page, ok := sitePageRequest(c)
		if !ok {
			return
		}
		pageResult, err := service.List(c.Request.Context(), principal.UserID, monitor.Status(statusText), page)
		if err != nil {
			writeError(c, err)
			return
		}
		items := make([]monitorRecordResponse, 0, len(pageResult.Items))
		for _, item := range pageResult.Items {
			items = append(items, monitorRecordToResponse(item))
		}
		c.Header("Cache-Control", "no-store")
		c.JSON(http.StatusOK, gin.H{"items": items, "next_cursor": cursorPointer(pageResult.NextCursor)})
	})

	group.GET("/monitors/:id", func(c *gin.Context) {
		principal, ok := monitorPrincipal(c, identity.ScopeTaskRead)
		if !ok {
			return
		}
		if service == nil {
			serviceUnavailable(c)
			return
		}
		record, err := service.Get(c.Request.Context(), principal.UserID, c.Param("id"))
		if err != nil {
			writeError(c, err)
			return
		}
		c.Header("Cache-Control", "no-store")
		c.JSON(http.StatusOK, monitorRecordToResponse(record))
	})

	group.GET("/monitors/:id/observations", func(c *gin.Context) {
		principal, ok := monitorPrincipal(c, identity.ScopeTaskRead)
		if !ok {
			return
		}
		if service == nil {
			serviceUnavailable(c)
			return
		}
		limit, ok := monitorObservationLimit(c)
		if !ok {
			return
		}
		items, err := service.ObservationHistory(c.Request.Context(), principal.UserID, c.Param("id"), limit)
		if err != nil {
			writeError(c, err)
			return
		}
		response := make([]monitorObservationResponse, 0, len(items))
		for _, item := range items {
			response = append(response, monitorObservationToResponse(item))
		}
		c.Header("Cache-Control", "no-store")
		c.JSON(http.StatusOK, gin.H{"items": response})
	})

	group.POST("/monitors/:id/actions", func(c *gin.Context) {
		principal, ok := monitorPrincipal(c, identity.ScopeTaskControl)
		if !ok {
			return
		}
		if service == nil {
			serviceUnavailable(c)
			return
		}
		var request monitorActionControlRequest
		if !decodeMonitorJSON(c, &request) {
			return
		}
		if request.ExpectedVersion == nil || *request.ExpectedVersion < 1 {
			writeError(c, domain.InvalidArgument("expected_version", "a positive monitor version is required"))
			return
		}
		key, ok := requiredIdempotencyKey(c)
		if !ok {
			return
		}
		record, err := service.Control(c.Request.Context(), principal.UserID, c.Param("id"), monitor.ControlAction(request.Action), *request.ExpectedVersion, key)
		if err != nil {
			writeError(c, err)
			return
		}
		c.Header("Cache-Control", "no-store")
		c.JSON(http.StatusOK, monitorRecordToResponse(record))
	})
}

func monitorPrincipal(c *gin.Context, scope identity.Scope) (identity.Principal, bool) {
	principal, ok := principalFrom(c)
	if !ok {
		unauthenticated(c)
		return identity.Principal{}, false
	}
	if !domain.ValidUserID(principal.UserID) || (principal.Kind != identity.KindSession && principal.Kind != identity.KindClient) ||
		(principal.Role != identity.RoleUser && !principal.Role.IsAdmin()) || !principal.HasScope(scope) ||
		principal.HostScope != "" || principal.ReplicaWorkspaceID != "" || len(principal.HostIDs) != 0 || len(principal.WorkspaceIDs) != 0 {
		writeError(c, domain.NewError(domain.CodeForbidden, "monitor access is not authorized"))
		return identity.Principal{}, false
	}
	return principal, true
}

func decodeMonitorJSON(c *gin.Context, target any) bool {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, monitorConfigBodyLimit)
	return decodeStrictJSON(c, target)
}

func monitorObservationLimit(c *gin.Context) (int32, bool) {
	cursor, ok := singleQuery(c, "cursor")
	if !ok {
		return 0, false
	}
	if cursor != "" {
		writeError(c, domain.InvalidArgument("cursor", "monitor observation history does not support cursors"))
		return 0, false
	}
	limit, ok := singleQuery(c, "limit")
	if !ok {
		return 0, false
	}
	if limit == "" {
		return 50, true
	}
	page, valid := requestPage(c)
	if !valid {
		return 0, false
	}
	return page.Limit, true
}

func monitorConditionFromRequest(request monitorConditionRequest) (monitor.Condition, error) {
	condition := monitor.Condition{Kind: monitor.ConditionKind(request.Kind)}
	payloadCount := 0
	for _, present := range []bool{request.File != nil, request.Process != nil, request.Web != nil, request.Task != nil} {
		if present {
			payloadCount++
		}
	}
	if payloadCount != 1 {
		return monitor.Condition{}, domain.InvalidArgument("condition", "monitor condition must include exactly one matching target")
	}
	switch condition.Kind {
	case monitor.ConditionFile:
		if request.File == nil {
			return monitor.Condition{}, domain.InvalidArgument("condition.file", "file condition is required")
		}
		if request.File.Baseline != nil {
			return monitor.Condition{}, domain.InvalidArgument("condition.file.baseline", "file baselines are captured by the server")
		}
		value := &monitor.FileCondition{Root: monitor.ResourceTarget{Kind: monitor.ResourceKind(request.File.Root.Kind), ID: request.File.Root.ID},
			Path: request.File.Path, Predicate: monitor.FilePredicate(request.File.Predicate)}
		condition.File = value
	case monitor.ConditionProcess:
		if request.Process == nil {
			return monitor.Condition{}, domain.InvalidArgument("condition.process", "process condition is required")
		}
		condition.Process = &monitor.ProcessCondition{Target: monitor.ResourceTarget{Kind: monitor.ResourceKind(request.Process.Target.Kind), ID: request.Process.Target.ID},
			PID: request.Process.PID, StartIdentity: request.Process.StartIdentity, Predicate: monitor.ProcessPredicate(request.Process.Predicate)}
	case monitor.ConditionWeb:
		if request.Web == nil {
			return monitor.Condition{}, domain.InvalidArgument("condition.web", "web condition is required")
		}
		condition.Web = &monitor.WebCondition{URL: request.Web.URL, Text: request.Web.Text, Predicate: monitor.WebPredicate(request.Web.Predicate)}
	case monitor.ConditionTask:
		if request.Task == nil {
			return monitor.Condition{}, domain.InvalidArgument("condition.task", "task condition is required")
		}
		condition.Task = &monitor.TaskCondition{TaskID: request.Task.TaskID, TaskRevision: request.Task.TaskRevision,
			Subject: monitor.TaskSubject(request.Task.Subject), AgentSessionID: request.Task.AgentSessionID,
			ExpectedTaskState: task.Status(request.Task.ExpectedTaskState), ExpectedAgentState: task.StepStatus(request.Task.ExpectedAgentState)}
	default:
		return monitor.Condition{}, domain.InvalidArgument("condition.kind", "monitor condition kind is invalid")
	}
	if err := validateMonitorConditionCreateRequest(condition); err != nil {
		return monitor.Condition{}, domain.InvalidArgument("condition", "monitor condition is invalid")
	}
	return condition, nil
}

func validateMonitorConditionCreateRequest(condition monitor.Condition) error {
	if condition.Kind == monitor.ConditionFile && condition.File != nil &&
		(condition.File.Predicate == monitor.FileDisappears || condition.File.Predicate == monitor.FileChanges) {
		file := *condition.File
		// The actual baseline is captured by the app service after authorization.
		// A structurally valid placeholder lets this layer reject malformed roots
		// and paths without accepting any caller supplied evidence.
		file.Baseline = &monitor.FileBaseline{Exists: true,
			SHA256Hex: "0000000000000000000000000000000000000000000000000000000000000000"}
		condition.File = &file
	}
	return condition.Validate()
}

func monitorConditionToRequest(value monitor.Condition) monitorConditionRequest {
	result := monitorConditionRequest{Kind: string(value.Kind)}
	switch value.Kind {
	case monitor.ConditionFile:
		if value.File != nil {
			file := &monitorFileConditionRequest{Root: monitorTargetRequest{Kind: string(value.File.Root.Kind), ID: value.File.Root.ID},
				Path: value.File.Path, Predicate: string(value.File.Predicate)}
			if value.File.Baseline != nil {
				file.Baseline = &monitorFileBaselineRequest{Exists: value.File.Baseline.Exists, SHA256Hex: value.File.Baseline.SHA256Hex}
			}
			result.File = file
		}
	case monitor.ConditionProcess:
		if value.Process != nil {
			result.Process = &monitorProcessConditionRequest{Target: monitorTargetRequest{Kind: string(value.Process.Target.Kind), ID: value.Process.Target.ID},
				PID: value.Process.PID, StartIdentity: value.Process.StartIdentity, Predicate: string(value.Process.Predicate)}
		}
	case monitor.ConditionWeb:
		if value.Web != nil {
			result.Web = &monitorWebConditionRequest{URL: value.Web.URL, Text: value.Web.Text, Predicate: string(value.Web.Predicate)}
		}
	case monitor.ConditionTask:
		if value.Task != nil {
			result.Task = &monitorTaskConditionRequest{TaskID: value.Task.TaskID, TaskRevision: value.Task.TaskRevision,
				Subject: string(value.Task.Subject), AgentSessionID: value.Task.AgentSessionID,
				ExpectedTaskState: string(value.Task.ExpectedTaskState), ExpectedAgentState: string(value.Task.ExpectedAgentState)}
		}
	}
	return result
}

func monitorRecordToResponse(value monitor.Record) monitorRecordResponse {
	var next *time.Time
	if value.NextCheckAt != nil {
		copy := *value.NextCheckAt
		next = &copy
	}
	var observation *monitorObservationResponse
	if value.LastObservation != nil {
		mapped := monitorObservationToResponse(*value.LastObservation)
		observation = &mapped
	}
	return monitorRecordResponse{ID: value.ID, ConversationID: value.ConversationID, Status: string(value.Status),
		Condition: monitorConditionToRequest(value.Condition), Policy: monitorPolicyRequest{Mode: string(value.Policy.Mode),
			CheckIntervalSeconds: int64(value.Policy.CheckInterval / time.Second), ExpiresAt: value.Policy.ExpiresAt},
		Action: monitorActionRequest{Kind: string(value.Action.Kind), ConversationID: value.Action.ConversationID, TaskID: value.Action.TaskID,
			TaskRevision: value.Action.TaskRevision, WaitSequence: value.Action.WaitSequence, EventType: value.Action.EventType, Objective: value.Action.Objective},
		Version: value.Version, Generation: value.Generation, NextCheckAt: next, LastObservation: observation,
		CreatedAt: value.CreatedAt, UpdatedAt: value.UpdatedAt}
}

func monitorObservationToResponse(value monitor.Observation) monitorObservationResponse {
	return monitorObservationResponse{Outcome: string(value.Outcome), Reason: value.Reason,
		Evidence: monitorEvidenceResponse{StateCode: value.Evidence.StateCode, TargetRevision: value.Evidence.TargetRevision,
			ElapsedMillis: value.Evidence.ElapsedMillis, ResponseTruncated: value.Evidence.ResponseTruncated}, CheckedAt: value.CheckedAt}
}
