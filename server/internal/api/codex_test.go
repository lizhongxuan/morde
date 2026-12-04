package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"morde/server/internal/domain"
	"morde/server/internal/domain/codex"
	"morde/server/internal/domain/identity"
)

const (
	codexTestSessionID = "l1234567"
	codexTestCommandID = "g1234567"
	codexTestProfile   = "work_profile-2"
	codexTestInstall   = "i1234567"
)

type codexRouteCall struct {
	name      string
	principal identity.Principal
	args      []any
}

type codexRouteStub struct {
	calls   []codexRouteCall
	err     error
	profile codex.ProfileConnection
	session codex.Session
	events  codex.EventPage
	command codex.Command
	claim   []codex.Command
	live    func(int64) (codex.EventPage, error)
}

func (s *codexRouteStub) record(principal identity.Principal, name string, args ...any) error {
	s.calls = append(s.calls, codexRouteCall{name: name, principal: principal, args: args})
	return s.err
}

func (s *codexRouteStub) Connect(_ context.Context, principal identity.Principal, input codex.ProfileConnectionRequest) (codex.ProfileConnection, error) {
	return s.profile, s.record(principal, "connect", input)
}

func (s *codexRouteStub) Revoke(_ context.Context, principal identity.Principal, profile string) error {
	return s.record(principal, "revoke", profile)
}

func (s *codexRouteStub) ListProfileConnections(_ context.Context, principal identity.Principal, installationID string) ([]codex.ProfileConnection, error) {
	return nil, s.record(principal, "profiles", installationID)
}

func (s *codexRouteStub) UpdateSessionDiscovery(_ context.Context, principal identity.Principal, profile string, update codex.ProfileSessionDiscoveryUpdate) (codex.ProfileConnection, error) {
	return s.profile, s.record(principal, "discovery status", profile, update)
}

func (s *codexRouteStub) Discover(_ context.Context, principal identity.Principal, input codex.Discover) (codex.Session, error) {
	return s.session, s.record(principal, "discover", input)
}

func (s *codexRouteStub) List(_ context.Context, principal identity.Principal, installationID, cursor string, limit int32) (codex.SessionPage, error) {
	return codex.SessionPage{Items: []codex.Session{s.session}, NextCursor: &s.session.ID}, s.record(principal, "list", installationID, cursor, limit)
}

func (s *codexRouteStub) Events(_ context.Context, principal identity.Principal, sessionID string, after int64, limit int32) (codex.EventPage, error) {
	return s.events, s.record(principal, "events", sessionID, after, limit)
}

func (s *codexRouteStub) LiveEvents(_ context.Context, principal identity.Principal, sessionID string, after int64, limit int32) (codex.EventPage, error) {
	if err := s.record(principal, "live events", sessionID, after, limit); err != nil {
		return codex.EventPage{}, err
	}
	return s.live(after)
}

func (s *codexRouteStub) CreateCommand(_ context.Context, principal identity.Principal, sessionID, key string, input codex.CommandInput) (codex.Command, error) {
	return s.command, s.record(principal, "create command", sessionID, key, input)
}

func (s *codexRouteStub) Claim(_ context.Context, principal identity.Principal) ([]codex.Command, error) {
	return s.claim, s.record(principal, "claim")
}

func (s *codexRouteStub) Result(_ context.Context, principal identity.Principal, commandID string, result codex.CommandResult) (codex.Command, error) {
	return s.command, s.record(principal, "result", commandID, result)
}

func (s *codexRouteStub) AppendEvents(_ context.Context, principal identity.Principal, sessionID string, batch codex.EventBatch) (codex.EventBatchAck, error) {
	ack := codex.EventBatchAck{Items: []codex.EventAck{{ProviderEventID: "note-8", Sequence: 8}}, LastSequence: 8}
	return ack, s.record(principal, "append events", sessionID, batch)
}

func (s *codexRouteStub) Delete(_ context.Context, principal identity.Principal, sessionID string) error {
	return s.record(principal, "delete", sessionID)
}

func codexRouteRouter(principal identity.Principal, service CodexService) http.Handler {
	router := gin.New()
	group := router.Group("/api", func(c *gin.Context) {
		if principal.UserID != "" {
			c.Set(principalKey, principal)
		}
		c.Next()
	})
	registerCodexRoutes(group, service)
	return router
}

func TestCodexRoutesForwardAuthorizedRequestsAndPreserveResponseShape(t *testing.T) {
	const base = "/api/codex"
	const profilePath = base + "/connections/" + codexTestProfile
	const sessionPath = base + "/sessions/" + codexTestSessionID
	const commandKey = "client-send-123"
	stamp := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	client := identity.Principal{UserID: testUserID, TokenID: testTokenID, Role: identity.RoleUser, Kind: identity.KindClient, ClientInstallationID: codexTestInstall}
	reader := identity.Principal{UserID: testUserID, TokenID: testTokenID, Role: identity.RoleUser, Kind: identity.KindSession}
	scopes := []codex.Scope{codex.ScopeRead, codex.ScopeLive}
	discovered, complete, pending := int64(3), int64(2), int64(7)
	input := codex.CommandInput{Type: codex.CommandSend, Text: "Continue"}
	for _, tc := range []struct {
		name, method, path, body, key string
		principal                     identity.Principal
		args                          []any
		status                        int
		bodyIncludes                  []string
	}{
		{name: "connect", method: http.MethodPost, path: base + "/connections", body: `{"profile_key":"work_profile-2","scopes":["read","live"]}`,
			principal: client, args: []any{codex.ProfileConnectionRequest{ProfileKey: codexTestProfile, Scopes: scopes}}, status: http.StatusOK,
			bodyIncludes: []string{`"profile_key":"work_profile-2"`, `"connected":true`, `"scopes":["read","live"]`}},
		{name: "profiles", method: http.MethodGet, path: base + "/connections?installation_id=" + codexTestInstall,
			principal: reader, args: []any{codexTestInstall}, status: http.StatusOK, bodyIncludes: []string{`{"items":[]}`}},
		{name: "discovery status", method: http.MethodPut, path: profilePath + "/session-discovery-status",
			body:      `{"session_discovery":{"state":"synced"},"history_sync":{"discovered_sessions":3,"history_complete_sessions":2,"pending_upload_event_count":7}}`,
			principal: client, args: []any{codexTestProfile, codex.ProfileSessionDiscoveryUpdate{
				SessionDiscovery: &codex.SessionDiscoveryUpdate{State: codex.DiscoverySynced},
				HistorySync:      &codex.HistorySyncProgressUpdate{DiscoveredSessions: &discovered, HistoryCompleteSessions: &complete, PendingUploadEventCount: &pending},
			}}, status: http.StatusOK, bodyIncludes: []string{`"session_discovery":{"state":"synced"`, `"pending_upload_event_count":7`}},
		{name: "revoke", method: http.MethodDelete, path: profilePath, principal: client, args: []any{codexTestProfile}, status: http.StatusNoContent},
		{name: "discover", method: http.MethodPost, path: base + "/sessions/discover",
			body:      `{"profile_key":"work_profile-2","thread_id":"native-thread","title":"Review","cwd_label":"demo","status":"idle","scopes":["read","live"]}`,
			principal: client, args: []any{codex.Discover{ProfileKey: codexTestProfile, ThreadID: "native-thread", Title: "Review", CWDLabel: "demo", Status: codex.SessionIdle, Scopes: scopes}},
			status: http.StatusOK, bodyIncludes: []string{`"session":{"id":"l1234567"`, `"thread_id":"native-thread"`}},
		{name: "list", method: http.MethodGet, path: base + "/sessions?installation_id=" + codexTestInstall + "&cursor=l7654321&limit=17",
			principal: reader, args: []any{codexTestInstall, "l7654321", int32(17)}, status: http.StatusOK,
			bodyIncludes: []string{`"items":[{"id":"l1234567"`, `"next_cursor":"l1234567"`}},
		{name: "events", method: http.MethodGet, path: sessionPath + "/events?after_sequence=7",
			principal: reader, args: []any{codexTestSessionID, int64(7), int32(100)}, status: http.StatusOK,
			bodyIncludes: []string{`"sequence":8`, `"payload":{"text":"Reply"}`, `"next_cursor":null`}},
		{name: "create command", method: http.MethodPost, path: sessionPath + "/commands", body: `{"type":"send","text":"Continue"}`, key: commandKey,
			principal: reader, args: []any{codexTestSessionID, commandKey, input}, status: http.StatusAccepted,
			bodyIncludes: []string{`"id":"g1234567"`, `"status":"waiting_pc"`}},
		{name: "claim", method: http.MethodPost, path: base + "/commands/claim", body: `{}`, principal: client, status: http.StatusOK,
			bodyIncludes: []string{`{"items":[]}`}},
		{name: "result", method: http.MethodPost, path: base + "/commands/" + codexTestCommandID + "/result",
			body: `{"status":"forwarded","provider_request_id":"upstream-request-1"}`, principal: client,
			args:   []any{codexTestCommandID, codex.CommandResult{Status: codex.CommandForwarded, ProviderRequestID: "upstream-request-1"}},
			status: http.StatusOK, bodyIncludes: []string{`"id":"g1234567"`, `"status":"forwarded"`}},
		{name: "append events", method: http.MethodPost, path: sessionPath + "/events",
			body:      `{"events":[{"provider_event_id":"note-8","kind":"assistant_message","source":"live","occurred_at":"2026-01-02T03:04:05Z","payload":{"text":"Reply"}}]}`,
			principal: client, args: []any{codexTestSessionID, codex.EventBatch{Events: []codex.EventInput{{ProviderEventID: "note-8",
				Kind: codex.EventAssistantMessage, Source: codex.EventSourceLive, OccurredAt: stamp, Payload: map[string]any{"text": "Reply"}}}}},
			status: http.StatusOK, bodyIncludes: []string{`"items":[{"provider_event_id":"note-8","sequence":8}]`, `"last_sequence":8`}},
		{name: "delete", method: http.MethodDelete, path: sessionPath, principal: reader, args: []any{codexTestSessionID}, status: http.StatusNoContent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := &codexRouteStub{
				profile: codex.ProfileConnection{InstallationID: codexTestInstall, ProfileKey: codexTestProfile, Scopes: scopes,
					Connected: true, GrantVersion: 2, UpdatedAt: stamp,
					SessionDiscovery: &codex.SessionDiscoveryStatus{State: codex.DiscoverySynced, UpdatedAt: stamp},
					HistorySync:      &codex.HistorySyncProgress{DiscoveredSessions: discovered, HistoryCompleteSessions: complete, PendingUploadEventCount: pending}},
				session: codex.Session{ID: codexTestSessionID, OwnerID: testUserID, InstallationID: codexTestInstall, ThreadID: "native-thread", Scopes: scopes},
				events:  codex.EventPage{Items: []codex.Event{{SessionID: codexTestSessionID, Sequence: 8, Payload: map[string]any{"text": "Reply"}}}, CurrentSequence: 8},
				command: codex.Command{ID: codexTestCommandID, SessionID: codexTestSessionID, Type: input.Type, Status: codex.CommandWaitingPC, Input: input},
				claim:   []codex.Command{},
			}
			if tc.name == "result" {
				stub.command.Status = codex.CommandForwarded
			}
			serve := func(principal identity.Principal) *httptest.ResponseRecorder {
				return requestWithHeader(codexRouteRouter(principal, stub), tc.method, tc.path, tc.body, "", "", "Idempotency-Key", tc.key)
			}
			response := serve(tc.principal)
			if response.Code != tc.status {
				t.Fatalf("status=%d, want %d: %s", response.Code, tc.status, response.Body)
			}
			want := []codexRouteCall{{name: tc.name, principal: tc.principal, args: tc.args}}
			if !reflect.DeepEqual(stub.calls, want) {
				t.Fatalf("service calls = %#v, want %#v", stub.calls, want)
			}
			for _, fragment := range tc.bodyIncludes {
				if !strings.Contains(response.Body.String(), fragment) {
					t.Errorf("response missing %s: %s", fragment, response.Body)
				}
			}
			if tc.status == http.StatusNoContent && response.Body.Len() != 0 || strings.Contains(response.Body.String(), "owner_id") {
				t.Errorf("unexpected response body: %s", response.Body)
			}

			stub.calls = nil
			assertCodexRouteError(t, serve(identity.Principal{}), http.StatusUnauthorized, domain.CodeUnauthenticated, "")
			if len(stub.calls) != 0 {
				t.Fatal("unauthenticated request reached the service")
			}

			stub.err = domain.NewError(domain.CodeForbidden, "private service detail")
			response = serve(tc.principal)
			assertCodexRouteError(t, response, http.StatusForbidden, domain.CodeForbidden, "")
			if strings.Contains(response.Body.String(), "private service detail") || !reflect.DeepEqual(stub.calls, want) {
				t.Errorf("service error was not projected safely: %s, calls=%#v", response.Body, stub.calls)
			}
		})
	}
}

func TestCodexRoutesRejectInvalidInputsBeforeServiceCalls(t *testing.T) {
	const base = "/api/codex"
	const events = base + "/sessions/" + codexTestSessionID + "/events"
	stub := &codexRouteStub{}
	router := codexRouteRouter(identity.Principal{UserID: testUserID, Kind: identity.KindClient}, stub)
	for _, tc := range []struct{ name, method, path, body, field string }{
		{"untrusted owner", http.MethodPost, base + "/connections", `{"owner_id":"u7654321"}`, "body"},
		{"invalid profile path", http.MethodDelete, base + "/connections/bad.profile", "", "profile_key"},
		{"untrusted installation", http.MethodPut, base + "/connections/" + codexTestProfile + "/session-discovery-status", `{"installation_id":"i7654321"}`, "body"},
		{"untrusted discovery owner", http.MethodPost, base + "/sessions/discover", `{"owner_id":"u7654321"}`, "body"},
		{"zero session limit", http.MethodGet, base + "/sessions?limit=0", "", "limit"},
		{"too many sessions", http.MethodGet, base + "/sessions?limit=101", "", "limit"},
		{"invalid event session", http.MethodGet, base + "/sessions/z1234567/events", "", "session_id"},
		{"negative event cursor", http.MethodGet, events + "?after_sequence=-1", "", "after_sequence"},
		{"overflowing live event cursor", http.MethodGet, events + "/stream?after_sequence=9223372036854775808", "", "after_sequence"},
		{"non-numeric event limit", http.MethodGet, events + "?limit=all", "", "limit"},
		{"missing command key", http.MethodPost, base + "/sessions/" + codexTestSessionID + "/commands", `{"type":"send","text":"Continue"}`, ""},
		{"non-empty claim", http.MethodPost, base + "/commands/claim", `{"command_id":"g1234567"}`, "body"},
		{"invalid command ID", http.MethodPost, base + "/commands/l1234567/result", `{"status":"completed"}`, "command_id"},
		{"trailing append body", http.MethodPost, events, `{"events":[]} {}`, "body"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := request(router, tc.method, tc.path, tc.body, "", "")
			assertCodexRouteError(t, response, http.StatusBadRequest, domain.CodeInvalidArgument, tc.field)
			if len(stub.calls) != 0 {
				t.Fatalf("invalid request reached the service: %#v", stub.calls)
			}
		})
	}
}

func assertCodexRouteError(t *testing.T, response *httptest.ResponseRecorder, status int, code domain.ErrorCode, field string) {
	t.Helper()
	var result struct {
		Error struct {
			Code    domain.ErrorCode  `json:"code"`
			Details map[string]string `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil || response.Code != status || result.Error.Code != code ||
		result.Error.Details == nil || result.Error.Details["field"] != field {
		t.Fatalf("response = %d %s, want %d %s (field %q), decode error=%v", response.Code, response.Body, status, code, field, err)
	}
}

type codexStreamRecorder struct {
	*httptest.ResponseRecorder
}

func (*codexStreamRecorder) SetWriteDeadline(time.Time) error { return nil }

func TestCodexEventStreamResumesAtCursorAndStopsAtSequenceGap(t *testing.T) {
	const path = "/api/codex/sessions/" + codexTestSessionID + "/events/stream?after_sequence=7"
	principal := identity.Principal{UserID: testUserID, Kind: identity.KindSession}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	stub := &codexRouteStub{live: func(after int64) (codex.EventPage, error) {
		next := "9"
		switch after {
		case 7:
			return codex.EventPage{Items: []codex.Event{{Sequence: 8}, {Sequence: 9}}, NextCursor: &next}, nil
		case 9:
			return codex.EventPage{Items: []codex.Event{{Sequence: 10}, {Sequence: 12}}}, nil
		default:
			t.Fatalf("unexpected event cursor %d", after)
			return codex.EventPage{}, nil
		}
	}}
	response := &codexStreamRecorder{ResponseRecorder: httptest.NewRecorder()}
	codexRouteRouter(principal, stub).ServeHTTP(response, httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil))
	if response.Code != http.StatusOK || !response.Flushed || response.Header().Get("Content-Type") != "text/event-stream; charset=utf-8" {
		t.Fatalf("stream response = %d %v, flushed=%t", response.Code, response.Header(), response.Flushed)
	}
	frames := strings.Split(strings.TrimSpace(response.Body.String()), "\n\n")
	if len(frames) != 3 || !strings.HasPrefix(frames[0], "id: 8\nevent: codex\ndata: ") ||
		!strings.HasPrefix(frames[1], "id: 9\nevent: codex\ndata: ") || !strings.HasPrefix(frames[2], "id: 10\nevent: codex\ndata: ") {
		t.Fatalf("stream frames = %q, want contiguous events 8–10", frames)
	}
	want := []codexRouteCall{
		{name: "live events", principal: principal, args: []any{codexTestSessionID, int64(7), int32(100)}},
		{name: "live events", principal: principal, args: []any{codexTestSessionID, int64(9), int32(100)}},
	}
	if !reflect.DeepEqual(stub.calls, want) {
		t.Fatalf("live event calls = %#v, want %#v", stub.calls, want)
	}

	stub.calls = nil
	stub.err = domain.NewError(domain.CodeForbidden, "live grant revoked")
	assertCodexRouteError(t, request(codexRouteRouter(principal, stub), http.MethodGet, path, "", "", ""), http.StatusForbidden, domain.CodeForbidden, "")
	assertCodexRouteError(t, request(codexRouteRouter(identity.Principal{}, stub), http.MethodGet, path, "", "", ""), http.StatusUnauthorized, domain.CodeUnauthenticated, "")
}
