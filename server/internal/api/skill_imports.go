package api

import (
	"context"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"morde/server/internal/app"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/skillimport"
)

type skillImportRoutesService interface {
	Preview(context.Context, identity.Principal, app.SkillImportPreviewCommand) (app.SkillImportPreviewView, error)
	Confirm(context.Context, identity.Principal, app.SkillImportConfirmCommand) (app.SkillImportView, error)
	List(context.Context, identity.Principal) ([]app.SkillImportView, error)
	SetEnabled(context.Context, identity.Principal, string, int64, bool) (app.SkillImportView, error)
}

type skillImportFileSelectionRequest struct {
	Path         string `json:"path"`
	AttachmentID string `json:"attachment_id"`
}

type skillImportPreviewRequest struct {
	Files []skillImportFileSelectionRequest `json:"files"`
}

type skillImportConfirmRequest struct {
	PreviewID      string `json:"preview_id"`
	ManifestSHA256 string `json:"manifest_sha256"`
}

type skillImportActionRequest struct {
	Action           string `json:"action"`
	ExpectedRevision int64  `json:"expected_revision"`
}

type skillImportFileInfoResponse struct {
	Path      string `json:"path"`
	SizeBytes int64  `json:"size_bytes"`
	SHA256    string `json:"sha256"`
}

type skillImportPreviewResponse struct {
	PreviewID      string                        `json:"preview_id"`
	ManifestSHA256 string                        `json:"manifest_sha256"`
	Files          []skillImportFileInfoResponse `json:"files"`
	FileCount      int                           `json:"file_count"`
	TotalBytes     int64                         `json:"total_bytes"`
	ExpiresAt      string                        `json:"expires_at"`
	State          string                        `json:"state"`
	Replay         bool                          `json:"replay"`
}

type skillImportResponse struct {
	SkillID     string `json:"skill_id"`
	Version     int64  `json:"version"`
	Digest      string `json:"digest"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Enabled     bool   `json:"enabled"`
	Revision    int64  `json:"revision"`
	CreatedAt   string `json:"created_at"`
	UpdatedAt   string `json:"updated_at"`
	Replay      bool   `json:"replay"`
}

func RegisterSkillImportRoutes(group *gin.RouterGroup, service skillImportRoutesService) {
	if group == nil || service == nil {
		return
	}
	if shareService, ok := service.(skillShareRoutesService); ok {
		RegisterSkillShareRoutes(group, shareService)
	}
	group.POST("/skill-imports/preview", func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		principal, ok := principalFrom(c)
		if !ok {
			unauthenticated(c)
			return
		}
		var request skillImportPreviewRequest
		if !decodeStrictJSON(c, &request) || len(request.Files) == 0 || len(request.Files) > skillimport.MaxFiles {
			writeError(c, invalidPersonalMutationRequest("files"))
			return
		}
		idempotencyKey, ok := requiredIdempotencyKey(c)
		if !ok {
			return
		}
		files := make([]app.SkillImportFileSelection, 0, len(request.Files))
		for _, file := range request.Files {
			files = append(files, app.SkillImportFileSelection{Path: file.Path, AttachmentID: file.AttachmentID})
		}
		value, err := service.Preview(c.Request.Context(), principal,
			app.SkillImportPreviewCommand{IdempotencyKey: idempotencyKey, Files: files})
		if err != nil {
			writeError(c, err)
			return
		}
		response := skillImportPreviewResponse{
			PreviewID: value.PreviewID, ManifestSHA256: value.ManifestSHA256, FileCount: value.FileCount,
			TotalBytes: value.TotalBytes, ExpiresAt: value.ExpiresAt.UTC().Format(time.RFC3339Nano),
			State: string(value.State), Replay: value.Replay,
			Files: make([]skillImportFileInfoResponse, 0, len(value.Files)),
		}
		for _, file := range value.Files {
			response.Files = append(response.Files, skillImportFileInfoResponse{Path: file.Path, SizeBytes: file.Size, SHA256: file.SHA256})
		}
		c.JSON(http.StatusOK, response)
	})
	group.POST("/skill-imports", func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		principal, ok := principalFrom(c)
		if !ok {
			unauthenticated(c)
			return
		}
		var request skillImportConfirmRequest
		if !decodeStrictJSON(c, &request) {
			writeError(c, invalidPersonalMutationRequest("confirmation"))
			return
		}
		idempotencyKey, ok := requiredIdempotencyKey(c)
		if !ok {
			return
		}
		value, err := service.Confirm(c.Request.Context(), principal, app.SkillImportConfirmCommand{
			PreviewID: request.PreviewID, ManifestSHA256: request.ManifestSHA256, IdempotencyKey: idempotencyKey,
		})
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, skillImportResponseFrom(value))
	})
	group.GET("/skills", func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		principal, ok := principalFrom(c)
		if !ok {
			unauthenticated(c)
			return
		}
		values, err := service.List(c.Request.Context(), principal)
		if err != nil {
			writeError(c, err)
			return
		}
		response := make([]skillImportResponse, 0, len(values))
		for _, value := range values {
			response = append(response, skillImportResponseFrom(value))
		}
		c.JSON(http.StatusOK, response)
	})
	group.POST("/skills/:id/actions", func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		principal, ok := principalFrom(c)
		if !ok {
			unauthenticated(c)
			return
		}
		var request skillImportActionRequest
		if !decodeStrictJSON(c, &request) || (request.Action != "enable" && request.Action != "disable") || request.ExpectedRevision < 1 {
			writeError(c, invalidPersonalMutationRequest("action"))
			return
		}
		value, err := service.SetEnabled(c.Request.Context(), principal, c.Param("id"), request.ExpectedRevision, request.Action == "enable")
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, skillImportResponseFrom(value))
	})
}

func skillImportResponseFrom(value app.SkillImportView) skillImportResponse {
	return skillImportResponse{
		SkillID: value.SkillID, Version: value.Version, Digest: value.Digest, Name: value.Name,
		Description: value.Description, Enabled: value.Enabled, Revision: value.Revision,
		CreatedAt: value.CreatedAt.UTC().Format(time.RFC3339Nano), UpdatedAt: value.UpdatedAt.UTC().Format(time.RFC3339Nano), Replay: value.Replay,
	}
}
