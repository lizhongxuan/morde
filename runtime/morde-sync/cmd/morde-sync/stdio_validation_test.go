package main

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
)

func TestStdioRejectsUnsafeLiveSyncRequestsWithoutExposingParameters(t *testing.T) {
	const privatePath = "/private/workspace"
	const privateToken = "private-bearer-token"
	base := map[string]any{
		"base_url": "http://127.0.0.1:1", "bearer_token": privateToken,
		"workspace_id": testWorkspaceID, "directory": privatePath,
	}
	tooManyPaths := make([]string, maxScopeEntries+1)
	for i := range tooManyPaths {
		tooManyPaths[i] = fmt.Sprintf("file-%d", i)
	}
	tests := []struct {
		name  string
		field string
		value any
	}{
		{"rescan too short", "rescan_seconds", 4},
		{"rescan too long", "rescan_seconds", 3601},
		{"escaping scope", "scope", []string{"../outside"}},
		{"duplicate scope ignoring case", "scope", []string{"Docs", "docs"}},
		{"too many scope entries", "scope", tooManyPaths},
		{"invalid workspace", "workspace_id", "../outside"},
		{"unsupported URL scheme", "base_url", "file:///private"},
		{"unknown field", "extra", true},
	}
	var input bytes.Buffer
	for _, test := range tests {
		params := make(map[string]any, len(base)+1)
		for key, value := range base {
			params[key] = value
		}
		params[test.field] = test.value
		input.Write(marshalLine(t, map[string]any{"jsonrpc": "2.0", "id": test.name, "method": "live_sync", "params": params}))
		input.WriteByte('\n')
	}
	var output, diagnostics bytes.Buffer
	if err := run(&input, &output, &diagnostics); err != nil {
		t.Fatal(err)
	}
	messages := decodeMessages(t, output.String())
	if len(messages) != len(tests) {
		t.Fatalf("got %d responses, want %d", len(messages), len(tests))
	}
	for _, message := range messages {
		if message.Error == nil || message.Error.Code != -32602 {
			t.Errorf("unsafe live sync response = %+v", message)
		}
	}
	if strings.Contains(output.String(), privateToken) || strings.Contains(output.String(), privatePath) ||
		strings.Contains(diagnostics.String(), privateToken) || strings.Contains(diagnostics.String(), privatePath) {
		t.Fatal("invalid requests exposed the token or local path")
	}
}

func TestLiveSyncValidationAcceptsRescanBoundaries(t *testing.T) {
	params := liveSyncParams{BaseURL: "http://127.0.0.1:1", BearerToken: "token", WorkspaceID: testWorkspaceID, Directory: "/workspace"}
	for _, seconds := range []int{0, 5, 3600} {
		params.RescanSeconds = seconds
		if err := validateLiveSyncParams(params); err != nil {
			t.Errorf("rescan interval %d was rejected: %v", seconds, err)
		}
	}
}

func TestStdioRejectsMalformedRequestIDsAndTrailingJSON(t *testing.T) {
	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":true,"method":"cancel","params":{}}`,
		`{"jsonrpc":"2.0","id":1.5,"method":"cancel","params":{}}`,
		`{"jsonrpc":"2.0","id":"","method":"cancel","params":{}}`,
		`{"jsonrpc":"2.0","id":1,"method":"cancel","params":{}} {}`,
	}, "\n") + "\n"
	var output, diagnostics bytes.Buffer
	if err := run(strings.NewReader(input), &output, &diagnostics); err != nil {
		t.Fatal(err)
	}
	messages := decodeMessages(t, output.String())
	if len(messages) != 4 {
		t.Fatalf("responses = %d, want 4", len(messages))
	}
	for i, message := range messages {
		want := -32600
		if i == 3 {
			want = -32700
		}
		if message.Error == nil || message.Error.Code != want || string(message.ID) != "null" {
			t.Errorf("response %d = %+v, want error %d with null id", i, message, want)
		}
	}
}
