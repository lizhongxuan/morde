package api

import (
	"context"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/personal"
)

type TaskExperienceSkillCandidateService interface {
	CreateCandidate(context.Context, identity.Principal, string, string, string) (personal.Object, error)
}

type taskExperienceSkillCandidateRequest struct {
	ClaimID string `json:"claim_id"`
}

type taskExperienceSkillCandidateResponse struct {
	Object personalObjectResponse `json:"object"`
}

func registerTaskExperienceSkillCandidateRoute(group *gin.RouterGroup, service TaskExperienceSkillCandidateService) {
	if service == nil {
		return
	}
	group.POST("/tasks/:id/skill-candidates", func(c *gin.Context) {
		principal, ok := principalFrom(c)
		if !ok {
			unauthenticated(c)
			return
		}
		if !optionalMessageActor(c, principal) {
			return
		}
		var request taskExperienceSkillCandidateRequest
		if !decodeStrictJSON(c, &request) || len(request.ClaimID) == 0 || len(request.ClaimID) > 120 ||
			strings.TrimSpace(request.ClaimID) != request.ClaimID {
			writeError(c, invalidPersonalMutationRequest("claim_id"))
			return
		}
		mutationID, ok := requiredIdempotencyKey(c)
		if !ok {
			return
		}
		object, err := service.CreateCandidate(c.Request.Context(), principal, c.Param("id"), request.ClaimID, mutationID)
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, taskExperienceSkillCandidateResponse{Object: personalObjectResponse{
			ObjectType: object.ObjectType, ObjectID: object.ObjectID, Revision: object.Revision, Body: object.Body,
		}})
	})
}
