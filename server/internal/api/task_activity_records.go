package api

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/gin-gonic/gin"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
)

type TaskActivityRecordService interface {
	GetTaskActivityPage(context.Context, identity.Principal, string, app.TaskActivityRequest) (app.TaskActivityPage, error)
	GetTaskActivityContentPage(context.Context, identity.Principal, string, string, string) (app.TaskActivityContentPage, error)
}

func (h *api) registerTaskActivityRecords(group *gin.RouterGroup, service any) {
	activityService, ok := service.(TaskActivityRecordService)
	if !ok {
		return
	}
	group.GET("/tasks/:id/activity", h.getTaskActivityPage(activityService))
	group.GET("/tasks/:id/activity/:record_id", h.getTaskActivityContentPage(activityService))
}

func setTaskActivityNoStore(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	c.Header("Pragma", "no-cache")
	c.Header("Referrer-Policy", "no-referrer")
}

func validTaskActivityCursor(value string) bool {
	return value != "" && len(value) <= 8192 && utf8.ValidString(value) && !strings.ContainsRune(value, '\x00')
}

func oneTaskActivityQueryValue(query url.Values, key string) (string, bool) {
	values, exists := query[key]
	if !exists {
		return "", false
	}
	if len(values) != 1 {
		return "", true
	}
	return values[0], true
}

func (h *api) getTaskActivityPage(service TaskActivityRecordService) gin.HandlerFunc {
	return func(c *gin.Context) {
		setTaskActivityNoStore(c)
		if c.Request.ContentLength != 0 || len(c.Request.TransferEncoding) != 0 {
			writeError(c, domain.InvalidArgument("request", "task activity does not accept a body"))
			return
		}
		query, err := url.ParseQuery(c.Request.URL.RawQuery)
		if err != nil {
			writeError(c, domain.InvalidArgument("query", "task activity query is invalid"))
			return
		}
		for key := range query {
			if key != "agent_id" && key != "scope" && key != "cursor" && key != "after_cursor" {
				writeError(c, domain.InvalidArgument("query", "task activity query is invalid"))
				return
			}
		}
		agentID, hasAgentID := oneTaskActivityQueryValue(query, "agent_id")
		scope, hasScope := oneTaskActivityQueryValue(query, "scope")
		cursor, hasCursor := oneTaskActivityQueryValue(query, "cursor")
		afterCursor, hasAfterCursor := oneTaskActivityQueryValue(query, "after_cursor")
		if (hasAgentID && (agentID == "" || !validTaskAgentID(agentID))) ||
			(hasScope && scope != "unassigned") || hasAgentID == hasScope ||
			(hasCursor && !validTaskActivityCursor(cursor)) || (hasAfterCursor && !validTaskActivityCursor(afterCursor)) ||
			(hasCursor && hasAfterCursor) {
			writeError(c, domain.InvalidArgument("query", "task activity query is invalid"))
			return
		}
		principal, ok := principalFrom(c)
		if !ok {
			unauthenticated(c)
			return
		}
		taskID, ok := safeID(c, "id", domain.ValidTaskID)
		if !ok {
			return
		}
		request := app.TaskActivityRequest{Cursor: cursor, AfterCursor: afterCursor}
		if hasAgentID {
			request.AgentID = agentID
		} else {
			request.Scope = scope
		}
		page, err := service.GetTaskActivityPage(c.Request.Context(), principal, taskID, request)
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, page)
	}
}

func (h *api) getTaskActivityContentPage(service TaskActivityRecordService) gin.HandlerFunc {
	return func(c *gin.Context) {
		setTaskActivityNoStore(c)
		if c.Request.ContentLength != 0 || len(c.Request.TransferEncoding) != 0 {
			writeError(c, domain.InvalidArgument("request", "task activity detail does not accept a body"))
			return
		}
		query, err := url.ParseQuery(c.Request.URL.RawQuery)
		if err != nil {
			writeError(c, domain.InvalidArgument("query", "task activity detail query is invalid"))
			return
		}
		for key := range query {
			if key != "cursor" {
				writeError(c, domain.InvalidArgument("query", "task activity detail query is invalid"))
				return
			}
		}
		cursor, hasCursor := oneTaskActivityQueryValue(query, "cursor")
		if hasCursor && !validTaskActivityCursor(cursor) {
			writeError(c, domain.InvalidArgument("cursor", "task activity detail cursor is invalid"))
			return
		}
		principal, ok := principalFrom(c)
		if !ok {
			unauthenticated(c)
			return
		}
		taskID, ok := safeID(c, "id", domain.ValidTaskID)
		if !ok {
			return
		}
		recordID, ok := safeIDParam(c, "record_id", "record_id", func(value string) bool {
			return len(value) <= 2048 && utf8.ValidString(value) && !strings.ContainsAny(value, "/\\\x00") && value != ""
		})
		if !ok {
			return
		}
		page, err := service.GetTaskActivityContentPage(c.Request.Context(), principal, taskID, recordID, cursor)
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, page)
	}
}
