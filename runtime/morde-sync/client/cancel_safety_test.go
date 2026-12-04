package client

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
)

func TestCancelRetainsResumeStateUntilMatchingTerminalSessionIsConfirmed(t *testing.T) {
	cases := []struct {
		name        string
		workspaceID string
		sessionID   string
		state       string
		confirmed   bool
	}{
		{name: "cancelled session", workspaceID: testWorkspace, sessionID: testSession, state: "cancelled", confirmed: true},
		{name: "already completed session", workspaceID: testWorkspace, sessionID: testSession, state: "completed", confirmed: true},
		{name: "different workspace", workspaceID: "w7654321", sessionID: testSession, state: "cancelled"},
		{name: "different session", workspaceID: testWorkspace, sessionID: "p7654321", state: "cancelled"},
		{name: "still transferring", workspaceID: testWorkspace, sessionID: testSession, state: "transferring"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			directory, rootIdentity, _, _, err := selectSyncRoot(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			metadata := resumeMetadata{Version: 1, WorkspaceID: testWorkspace, Directory: directory, RootIdentity: rootIdentity,
				SessionID: testSession, Direction: "upload", Policy: "fill_missing", Scope: []string{}, IdempotencyKey: "local-test"}
			if err := writeResumeMetadata(directory, metadata); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = removeResumeMetadata(directory, testWorkspace, testSession) })
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/api/workspaces/"+testWorkspace+"/sync-sessions/"+testSession+"/cancel" ||
					r.Header.Get("Authorization") != "Bearer local-test-token" || r.Header.Get("Idempotency-Key") == "" {
					t.Errorf("unexpected cancellation request: %s %s", r.Method, r.URL.Path)
				}
				session := sessionFixture(nil, 0)
				session.WorkspaceID, session.ID, session.State = tc.workspaceID, tc.sessionID, tc.state
				_ = json.NewEncoder(w).Encode(session)
			}))
			defer server.Close()
			client, err := New(server.URL, "local-test-token", nil)
			if err != nil {
				t.Fatal(err)
			}
			_, err = client.Cancel(context.Background(), testWorkspace, testSession, directory)
			if (err == nil) != tc.confirmed {
				t.Errorf("cancel error = %v, want confirmed=%v", err, tc.confirmed)
			}
			_, readErr := readResumeMetadata(directory, testWorkspace)
			if tc.confirmed && !errors.Is(readErr, os.ErrNotExist) {
				t.Errorf("confirmed terminal cancellation retained checkpoint: %v", readErr)
			}
			if !tc.confirmed && readErr != nil {
				t.Errorf("unconfirmed cancellation lost checkpoint: %v", readErr)
			}
		})
	}
}

func TestCancelRejectsInvalidInputsAndRetainsCheckpointOnNetworkFailure(t *testing.T) {
	directory, rootIdentity, _, _, err := selectSyncRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	metadata := resumeMetadata{Version: 1, WorkspaceID: testWorkspace, Directory: directory, RootIdentity: rootIdentity,
		SessionID: testSession, Direction: "upload", Policy: "fill_missing", Scope: []string{}, IdempotencyKey: "local-test"}
	if err := writeResumeMetadata(directory, metadata); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = removeResumeMetadata(directory, testWorkspace, testSession) })
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		http.Error(w, "local-test-token private details", http.StatusServiceUnavailable)
	}))
	defer server.Close()
	client, err := New(server.URL, "local-test-token", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		ctx       context.Context
		workspace string
		session   string
		directory string
	}{
		{nil, testWorkspace, testSession, directory},
		{context.Background(), "bad", testSession, directory},
		{context.Background(), testWorkspace, "bad", directory},
		{context.Background(), testWorkspace, testSession, ""},
	} {
		if _, err := client.Cancel(tc.ctx, tc.workspace, tc.session, tc.directory); err == nil {
			t.Fatal("invalid cancellation request succeeded")
		}
	}
	if requests.Load() != 0 {
		t.Fatalf("invalid requests contacted the server %d times", requests.Load())
	}
	if _, err := client.Cancel(context.Background(), testWorkspace, testSession, directory); err == nil ||
		strings.Contains(err.Error(), "local-test-token") || strings.Contains(err.Error(), "private details") {
		t.Fatalf("network error was missing or leaked response details: %v", err)
	}
	if _, err := readResumeMetadata(directory, testWorkspace); err != nil {
		t.Fatalf("network failure removed checkpoint: %v", err)
	}
}
