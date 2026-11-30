package api

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
)

const maxTaskCandidateObservationResponseItems = 100

// TaskCandidateObservationService stores authenticated client assertions about
// the current candidate. These observations are not trusted runner receipts.
type TaskCandidateObservationService interface {
	RecordCandidateObservation(context.Context, identity.Principal, app.TaskCandidateObservationRequest) (app.TaskCandidateObservation, bool, error)
	ReadCurrentCandidateObservations(context.Context, identity.Principal, string, int64, int64) ([]app.TaskCandidateObservation, error)
}

type taskCandidateObservationEvidenceRefResponse struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
}

type taskCandidateObservationResponse struct {
	ID                        int64                                       `json:"id"`
	TaskID                    string                                      `json:"task_id"`
	OwnerID                   string                                      `json:"owner_id"`
	ObserverID                string                                      `json:"observer_id"`
	ClientInstallationID      string                                      `json:"client_installation_id"`
	ClientPlatform            string                                      `json:"client_platform"`
	TaskRevision              int64                                       `json:"task_revision"`
	PlanRevision              int64                                       `json:"plan_revision"`
	RequirementID             string                                      `json:"requirement_id"`
	RequirementManifestSHA256 string                                      `json:"requirement_manifest_sha256"`
	WorkspaceID               string                                      `json:"workspace_id"`
	WorkspaceRevision         int64                                       `json:"workspace_revision"`
	WorkspaceManifestSHA256   string                                      `json:"workspace_manifest_sha256"`
	ClientEventID             string                                      `json:"client_event_id"`
	ClientBuildIdentity       string                                      `json:"client_build_identity"`
	ClientBuildIdentityStatus string                                      `json:"client_build_identity_status"`
	Surface                   string                                      `json:"surface"`
	InputAction               string                                      `json:"input_action"`
	ExpectedPostcondition     string                                      `json:"expected_postcondition"`
	ObservedResult            app.TaskCandidateObservationResult          `json:"observed_result"`
	EvidenceRef               taskCandidateObservationEvidenceRefResponse `json:"evidence_ref"`
	Source                    string                                      `json:"source"`
	ObservedAt                time.Time                                   `json:"observed_at"`
}

type taskCandidateObservationListResponse struct {
	Items     []taskCandidateObservationResponse `json:"items"`
	Truncated bool                               `json:"truncated"`
}

type taskCandidateObservationPostResponse struct {
	Item     taskCandidateObservationResponse `json:"item"`
	Replayed bool                             `json:"replayed"`
}

func (h *api) registerTaskCandidateObservations(group *gin.RouterGroup, service TaskCandidateObservationService) {
	if service == nil {
		return
	}
	group.POST("/tasks/:id/candidate-observations", h.recordTaskCandidateObservation(service))
	group.GET("/tasks/:id/candidate-observations", h.listTaskCandidateObservations(service))
}

func (h *api) recordTaskCandidateObservation(service TaskCandidateObservationService) gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.Request.URL.RawQuery != "" {
			writeError(c, domain.InvalidArgument("query", "unexpected query parameters"))
			return
		}
		principal, ok := installedUserSession(c)
		if !ok {
			unauthenticated(c)
			return
		}
		taskID, ok := safeID(c, "id", domain.ValidTaskID)
		if !ok {
			return
		}
		var request app.TaskCandidateObservationRequest
		if !decodeStrictTaskJSON(c, &request) {
			return
		}
		if request.TaskID != taskID {
			writeError(c, domain.InvalidArgument("task_id", "body Task ID must match the request path"))
			return
		}
		if err := app.ValidateTaskCandidateObservationRequest(request); err != nil {
			writeError(c, err)
			return
		}
		observation, created, err := service.RecordCandidateObservation(c.Request.Context(), principal, request)
		if err != nil {
			writeError(c, err)
			return
		}
		c.Header("Cache-Control", "no-store")
		response := taskCandidateObservationPostResponse{Item: toTaskCandidateObservationResponse(observation), Replayed: !created}
		if created {
			c.JSON(http.StatusCreated, response)
			return
		}
		c.JSON(http.StatusOK, response)
	}
}

func (h *api) listTaskCandidateObservations(service TaskCandidateObservationService) gin.HandlerFunc {
	return func(c *gin.Context) {
		principal, ok := installedUserSession(c)
		if !ok {
			unauthenticated(c)
			return
		}
		taskID, ok := safeID(c, "id", domain.ValidTaskID)
		if !ok {
			return
		}
		query := c.Request.URL.Query()
		if len(query) != 2 || len(query["task_revision"]) != 1 || len(query["plan_revision"]) != 1 {
			writeError(c, domain.InvalidArgument("query", "exactly one task_revision and plan_revision are required"))
			return
		}
		taskRevision, taskErr := strconv.ParseInt(query.Get("task_revision"), 10, 64)
		planRevision, planErr := strconv.ParseInt(query.Get("plan_revision"), 10, 64)
		if taskErr != nil || planErr != nil || taskRevision < 0 || planRevision < 1 {
			writeError(c, domain.InvalidArgument("query", "task_revision and plan_revision are invalid"))
			return
		}
		items, err := service.ReadCurrentCandidateObservations(c.Request.Context(), principal, taskID, taskRevision, planRevision)
		if err != nil {
			writeError(c, err)
			return
		}
		truncated := len(items) > maxTaskCandidateObservationResponseItems
		if truncated {
			items = items[:maxTaskCandidateObservationResponseItems]
		}
		response := taskCandidateObservationListResponse{Items: make([]taskCandidateObservationResponse, 0, len(items)), Truncated: truncated}
		for _, item := range items {
			response.Items = append(response.Items, toTaskCandidateObservationResponse(item))
		}
		c.Header("Cache-Control", "no-store")
		c.JSON(http.StatusOK, response)
	}
}

func installedUserSession(c *gin.Context) (identity.Principal, bool) {
	principal, ok := principalFrom(c)
	if !ok || principal.Kind != identity.KindSession || principal.Role != identity.RoleUser ||
		!domain.ValidUserID(principal.UserID) || !domain.ValidTokenID(principal.TokenID) ||
		!domain.ValidClientInstallationID(principal.ClientInstallationID) || principal.HostScope != "" ||
		principal.HostGeneration != 0 || principal.ReplicaWorkspaceID != "" || principal.BindingVersion != 0 ||
		len(principal.HostIDs) != 0 || len(principal.WorkspaceIDs) != 0 || len(principal.Scopes) != 0 {
		return identity.Principal{}, false
	}
	return principal, true
}

func toTaskCandidateObservationResponse(value app.TaskCandidateObservation) taskCandidateObservationResponse {
	return taskCandidateObservationResponse{
		ID: value.ID, TaskID: value.TaskID, OwnerID: value.OwnerID, ObserverID: value.ObserverID,
		ClientInstallationID: value.ClientInstallationID, ClientPlatform: value.ClientPlatform,
		TaskRevision: value.TaskRevision, PlanRevision: value.PlanRevision, RequirementID: string(value.RequirementID),
		RequirementManifestSHA256: value.RequirementManifestSHA256, WorkspaceID: value.WorkspaceID,
		WorkspaceRevision: value.WorkspaceRevision, WorkspaceManifestSHA256: value.WorkspaceManifestSHA256,
		ClientEventID: value.ClientEventID, ClientBuildIdentity: value.ClientBuildIdentity,
		ClientBuildIdentityStatus: value.ClientBuildIdentityStatus, Surface: value.Surface, InputAction: value.InputAction,
		ExpectedPostcondition: value.ExpectedPostcondition, ObservedResult: value.ObservedResult,
		EvidenceRef: taskCandidateObservationEvidenceRefResponse{Kind: string(value.EvidenceRef.Kind), ID: value.EvidenceRef.ID},
		Source:      value.Source, ObservedAt: value.ObservedAt,
	}
}
