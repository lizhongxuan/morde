package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"morde/server/internal/app"
)

func TestTaskConversationPrivacyErrorUsesSafeClientMessage(t *testing.T) {
	router := gin.New()
	router.GET("/task-content", func(c *gin.Context) { writeError(c, app.TaskConversationContentUnavailable()) })
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/task-content", nil))
	body := response.Body.String()
	if response.Code != http.StatusForbidden || !strings.Contains(body, `"reason":"privacy_context_blocked"`) ||
		!strings.Contains(body, "conversation was interrupted; continue in a new conversation") ||
		strings.Contains(body, "任务所属的会话已中断") {
		t.Fatalf("Task privacy error did not use its safe client projection: %d %s", response.Code, body)
	}
}
