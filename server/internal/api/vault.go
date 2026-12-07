package api

import (
	"context"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"morde/server/internal/app"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/vault"
)

type vaultRoutesService interface {
	Create(context.Context, identity.Principal, app.CreateSecretCommand) (app.SecretView, bool, error)
	List(context.Context, identity.Principal) ([]app.SecretView, error)
	Rotate(context.Context, identity.Principal, string, app.RotateSecretCommand) (app.SecretView, bool, error)
	Revoke(context.Context, identity.Principal, string, app.RevokeSecretCommand) (app.SecretView, bool, error)
}

type vaultCreateRequest struct {
	Name  string      `json:"name"`
	Scope vault.Scope `json:"scope"`
	Value string      `json:"value"`
}

type vaultRotateRequest struct {
	ExpectedVersion int64  `json:"expected_version"`
	Value           string `json:"value"`
}

type vaultRevokeRequest struct {
	ExpectedVersion int64 `json:"expected_version"`
}

type vaultMetadataResponse struct {
	ID        string      `json:"id"`
	Name      string      `json:"name"`
	Scope     vault.Scope `json:"scope"`
	Version   int64       `json:"version"`
	Status    string      `json:"status"`
	CreatedAt string      `json:"created_at"`
	UpdatedAt string      `json:"updated_at"`
	RevokedAt *string     `json:"revoked_at,omitempty"`
}

type vaultMutationResponse struct {
	Secret   vaultMetadataResponse `json:"secret"`
	Replayed bool                  `json:"replayed"`
}

func RegisterVaultRoutes(group *gin.RouterGroup, service vaultRoutesService) {
	if group == nil || service == nil {
		return
	}
	group.GET("/vault/secrets", func(c *gin.Context) {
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
		response := make([]vaultMetadataResponse, 0, len(values))
		for _, value := range values {
			response = append(response, vaultMetadataFrom(value))
		}
		c.JSON(http.StatusOK, response)
	})
	group.POST("/vault/secrets", func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		principal, ok := principalFrom(c)
		if !ok {
			unauthenticated(c)
			return
		}
		var request vaultCreateRequest
		if !decodeStrictJSON(c, &request) {
			writeError(c, invalidPersonalMutationRequest("secret"))
			return
		}
		idempotencyKey, ok := requiredIdempotencyKey(c)
		if !ok {
			return
		}
		secretValue := []byte(request.Value)
		request.Value = ""
		defer clear(secretValue)
		value, replayed, err := service.Create(c.Request.Context(), principal,
			app.CreateSecretCommand{Name: request.Name, Scope: request.Scope, Value: secretValue, IdempotencyKey: idempotencyKey})
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, vaultMutationResponse{Secret: vaultMetadataFrom(value), Replayed: replayed})
	})
	group.PUT("/vault/secrets/:id", func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		principal, ok := principalFrom(c)
		if !ok {
			unauthenticated(c)
			return
		}
		var request vaultRotateRequest
		if !decodeStrictJSON(c, &request) {
			writeError(c, invalidPersonalMutationRequest("rotation"))
			return
		}
		idempotencyKey, ok := requiredIdempotencyKey(c)
		if !ok {
			return
		}
		secretValue := []byte(request.Value)
		request.Value = ""
		defer clear(secretValue)
		value, replayed, err := service.Rotate(c.Request.Context(), principal, c.Param("id"),
			app.RotateSecretCommand{ExpectedVersion: request.ExpectedVersion, Value: secretValue, IdempotencyKey: idempotencyKey})
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, vaultMutationResponse{Secret: vaultMetadataFrom(value), Replayed: replayed})
	})
	group.DELETE("/vault/secrets/:id", func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		principal, ok := principalFrom(c)
		if !ok {
			unauthenticated(c)
			return
		}
		var request vaultRevokeRequest
		if !decodeStrictJSON(c, &request) {
			writeError(c, invalidPersonalMutationRequest("revocation"))
			return
		}
		idempotencyKey, ok := requiredIdempotencyKey(c)
		if !ok {
			return
		}
		value, replayed, err := service.Revoke(c.Request.Context(), principal, c.Param("id"),
			app.RevokeSecretCommand{ExpectedVersion: request.ExpectedVersion, IdempotencyKey: idempotencyKey})
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, vaultMutationResponse{Secret: vaultMetadataFrom(value), Replayed: replayed})
	})
}

func vaultMetadataFrom(value app.SecretView) vaultMetadataResponse {
	response := vaultMetadataResponse{
		ID: value.ID, Name: value.Name, Scope: value.Scope, Version: value.Version, Status: string(value.Status),
		CreatedAt: value.CreatedAt.UTC().Format(time.RFC3339Nano), UpdatedAt: value.UpdatedAt.UTC().Format(time.RFC3339Nano),
	}
	if value.RevokedAt != nil {
		formatted := value.RevokedAt.UTC().Format(time.RFC3339Nano)
		response.RevokedAt = &formatted
	}
	return response
}
