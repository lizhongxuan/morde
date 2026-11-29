package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/zap"

	"morde/server/internal/api"
	"morde/server/internal/app"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
)

func TestPersonalAgentClarificationProjectsActionAndAcceptsOnlyCurrentVersion(t *testing.T) {
	t.Run("live clarification wait", func(t *testing.T) { verifyPersonalAgentClarificationProjection(t, false) })
	t.Run("initial file choice", func(t *testing.T) { verifyPersonalAgentClarificationProjection(t, true) })
}

func verifyPersonalAgentClarificationProjection(t *testing.T, initial bool) {
	t.Helper()
	ctx := context.Background()
	store, credentials, _, owner := clientLoginFixture(t)
	login, err := credentials.Login(ctx, owner.Name, "client-password-123", "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	principal, err := credentials.VerifySession(ctx, login.Credential)
	if err != nil {
		t.Fatal(err)
	}
	token, err := store.GetTokenByID(ctx, principal.TokenID)
	if err != nil {
		t.Fatal(err)
	}
	submission := newTestTaskSubmission(t, owner.ID, "", "clarification-projection-0001", "Prepare a report.")
	submission.Task.Authorization = task.Authorization{Kind: string(identity.KindSession), TokenID: token.ID,
		Version: 1, ExpiresAt: &token.ExpiresAt}
	if initial {
		steps, pending, err := newConversationRouteFileDeliveryClarification(submission.Task.ID, false)
		if err != nil {
			t.Fatal(err)
		}
		submission.Task.Status = task.StatusWaitingUser
		submission.Task.WaitingReason = "clarification_required"
		submission.Task.CurrentStep = steps[1].ID
		submission.Task.FileDeliveryIntent = task.FileDeliveryUnclear
		submission.InitialEvent = task.Event{Type: "task.waiting_user", Payload: []byte(`{"status":"waiting_user","reason":"clarification_required"}`)}
		submission.InitialSteps, submission.InitialClarificationRequest = steps, pending
	}
	created, err := store.SubmitTask(ctx, submission)
	if err != nil {
		t.Fatal(err)
	}
	current := created.Task
	if !initial {
		claimed, found, err := store.ClaimNextTask(ctx, "clarification-projection", time.Minute)
		if err != nil || !found || claimed.ID != current.ID || claimed.CurrentRevision == nil {
			t.Fatalf("claim Task revision: task=%q revision=%v found=%t err=%v", claimed.ID, claimed.CurrentRevision, found, err)
		}
		if err := persistBrowserClarificationOutcome(ctx, store, claimed); err != nil {
			t.Fatal(err)
		}
	}

	tasks, err := app.NewTaskService(store, credentials, k4FixtureModelCatalog{})
	if err != nil {
		t.Fatal(err)
	}
	router, err := api.New(api.Deps{Hosts: nativeAcceptanceHosts{}, TLSAuthorizer: nativeAcceptanceTLS{},
		Verifier: credentials, Auth: nativeAcceptanceAuth{credentials: credentials}, Tasks: tasks},
		api.Options{Logger: zap.NewNop(), Metrics: prometheus.NewRegistry(), APIMaxBodyBytes: 1 << 20,
			MCPMaxBodyBytes: 1 << 20, SessionTTL: time.Hour, HostScheme: "http", PortalDomain: "morde.test",
			HostSuffix: "hosts.invalid", PreviewPortMin: 1024})
	if err != nil {
		t.Fatal(err)
	}
	taskURL := "/api/tasks/" + current.ID
	request := func(method, path, body, key string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://morde.test"+path, strings.NewReader(body))
		req.AddCookie(&http.Cookie{Name: "ch_portal", Value: login.Credential})
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Idempotency-Key", key)
			req.Header.Set("Origin", "http://morde.test")
		}
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, req)
		return recorder
	}
	type clarificationProjection struct {
		Status         task.Status        `json:"status"`
		WaitingReason  string             `json:"waiting_reason"`
		ConversationID string             `json:"conversation_id"`
		EventSequence  int64              `json:"event_sequence"`
		Attention      *app.TaskAttention `json:"attention"`
		Request        *struct {
			ID       string `json:"id"`
			Version  int64  `json:"version"`
			Question string `json:"question"`
		} `json:"clarification_request"`
	}
	read := func() clarificationProjection {
		t.Helper()
		response := request(http.MethodGet, taskURL, "", "")
		var projection clarificationProjection
		if err := json.Unmarshal(response.Body.Bytes(), &projection); err != nil || response.Code != http.StatusOK {
			t.Fatalf("read Task HTTP projection: status=%d err=%v body=%s", response.Code, err, response.Body.String())
		}
		return projection
	}

	waiting := read()
	if waiting.Status != task.StatusWaitingUser || waiting.WaitingReason != "clarification_required" ||
		waiting.ConversationID != current.ConversationID || waiting.Request == nil || waiting.Request.Question == "" ||
		waiting.Attention == nil || waiting.Attention.Kind != app.TaskAttentionNeedsUserAction ||
		waiting.Attention.Reason != "clarification_required" ||
		waiting.Attention.Action == nil || *waiting.Attention.Action != app.TaskAttentionActionClarify ||
		waiting.Attention.EventSequence != waiting.EventSequence {
		t.Fatalf("Task question not actionable in the original conversation: status=%s reason=%s request=%+v attention=%+v",
			waiting.Status, waiting.WaitingReason, waiting.Request, waiting.Attention)
	}

	if !initial {
		_, err := store.pool.Exec(ctx, `UPDATE task_steps SET tool_call_key='partial-tool-identity'
WHERE task_id=$1 AND id=(SELECT current_step FROM tasks WHERE id=$1)`, current.ID)
		var constraintError *pgconn.PgError
		if !errors.As(err, &constraintError) || constraintError.Code != "23514" ||
			constraintError.ConstraintName != "task_steps_tool_call_identity_check" {
			t.Fatalf("revision-bound clarification accepted a partial tool identity: %v", err)
		}
	}

	const answer = "Use the reports directory."
	submit := func(version int64, key string) *httptest.ResponseRecorder {
		t.Helper()
		fields := map[string]any{"clarification_id": waiting.Request.ID, "clarification_version": version, "answer": answer}
		if initial {
			fields["file_delivery_intent"] = task.FileDeliveryNone
		}
		body, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		return request(http.MethodPost, taskURL+"/inputs", string(body), key)
	}
	if stale := submit(waiting.Request.Version+1, "stale-clarification-projection-0001"); stale.Code != http.StatusConflict {
		t.Fatalf("stale clarification version: status=%d body=%s", stale.Code, stale.Body.String())
	}
	afterStale := read()
	if afterStale.Status != task.StatusWaitingUser || afterStale.EventSequence != waiting.EventSequence ||
		afterStale.Request == nil || *afterStale.Request != *waiting.Request {
		t.Fatalf("stale response changed the pending clarification: projection=%+v", afterStale)
	}
	if accepted := submit(waiting.Request.Version, "current-clarification-projection-0001"); accepted.Code != http.StatusAccepted {
		t.Fatalf("current clarification version: status=%d body=%s", accepted.Code, accepted.Body.String())
	}
	resumed := read()
	if resumed.Status != task.StatusQueued || resumed.Request != nil || resumed.Attention != nil ||
		resumed.ConversationID != waiting.ConversationID || resumed.EventSequence <= waiting.EventSequence {
		t.Fatalf("resolved clarification should disappear from the same Task: projection=%+v", resumed)
	}
}
