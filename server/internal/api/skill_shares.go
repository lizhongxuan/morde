package api

import (
	"context"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"morde/server/internal/app"
	"morde/server/internal/domain/identity"
)

type skillShareRoutesService interface {
	CreateShare(context.Context, identity.Principal, string, app.SkillShareCreateCommand) (app.SkillShareView, error)
	ListShares(context.Context, identity.Principal, string) ([]app.SkillShareView, error)
	RevokeShare(context.Context, identity.Principal, string, string, int64) (app.SkillShareView, error)
}

type skillShareCreateRequest struct {
	Version               int64  `json:"version"`
	ExpectedSkillRevision int64  `json:"expected_skill_revision"`
	ProjectID             string `json:"project_id"`
	MemberID              string `json:"member_id"`
}

type skillShareRevokeRequest struct {
	ExpectedRevision int64 `json:"expected_revision"`
}

type skillShareResponse struct {
	ShareID     string     `json:"share_id"`
	SkillID     string     `json:"skill_id"`
	Version     int64      `json:"version"`
	Digest      string     `json:"digest"`
	Name        string     `json:"name"`
	Description string     `json:"description"`
	ProjectID   string     `json:"project_id"`
	MemberID    string     `json:"member_id"`
	State       string     `json:"state"`
	Available   bool       `json:"available"`
	Revision    int64      `json:"revision"`
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
	RevokedAt   *time.Time `json:"revoked_at"`
	Replay      bool       `json:"replay"`
}

// RegisterSkillShareRoutes binds owner-managed project grants. The service
// derives the grant owner from the authenticated principal and never accepts a
// package body or owner ID from the client.
func RegisterSkillShareRoutes(group *gin.RouterGroup, service skillShareRoutesService) {
	if group == nil || service == nil {
		return
	}
	group.POST("/skills/:id/shares", func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		principal, ok := principalFrom(c)
		if !ok {
			unauthenticated(c)
			return
		}
		var request skillShareCreateRequest
		if !decodeStrictJSON(c, &request) || request.Version < 1 || request.ExpectedSkillRevision < 1 {
			writeError(c, invalidPersonalMutationRequest("skill_share"))
			return
		}
		idempotencyKey, ok := requiredIdempotencyKey(c)
		if !ok {
			return
		}
		value, err := service.CreateShare(c.Request.Context(), principal, c.Param("id"), app.SkillShareCreateCommand{
			Version: request.Version, ExpectedSkillRevision: request.ExpectedSkillRevision,
			ProjectID: request.ProjectID, MemberID: request.MemberID, IdempotencyKey: idempotencyKey,
		})
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, skillShareResponseFrom(value))
	})
	group.GET("/skills/:id/shares", func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		principal, ok := principalFrom(c)
		if !ok {
			unauthenticated(c)
			return
		}
		values, err := service.ListShares(c.Request.Context(), principal, c.Param("id"))
		if err != nil {
			writeError(c, err)
			return
		}
		response := make([]skillShareResponse, 0, len(values))
		for _, value := range values {
			response = append(response, skillShareResponseFrom(value))
		}
		c.JSON(http.StatusOK, response)
	})
	group.DELETE("/skills/:id/shares/:share_id", func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		principal, ok := principalFrom(c)
		if !ok {
			unauthenticated(c)
			return
		}
		var request skillShareRevokeRequest
		if !decodeStrictJSON(c, &request) || request.ExpectedRevision < 1 {
			writeError(c, invalidPersonalMutationRequest("skill_share"))
			return
		}
		value, err := service.RevokeShare(c.Request.Context(), principal, c.Param("id"), c.Param("share_id"), request.ExpectedRevision)
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, skillShareResponseFrom(value))
	})
}

func skillShareResponseFrom(value app.SkillShareView) skillShareResponse {
	return skillShareResponse{
		ShareID: value.ShareID, SkillID: value.SkillID, Version: value.Version, Digest: value.Digest,
		Name: value.Name, Description: value.Description, ProjectID: value.ProjectID, MemberID: value.MemberID,
		State: string(value.State), Available: value.Available, Revision: value.Revision,
		CreatedAt: value.CreatedAt.UTC(), UpdatedAt: value.UpdatedAt.UTC(),
		RevokedAt: value.RevokedAt, Replay: value.Replay,
	}
}
