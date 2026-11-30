package app

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"testing"

	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
	"morde/server/internal/domain/workspace"
)

func TestCloudDSHWorkspaceRangeReadsOnlyTouchedBlocksAtPinnedRevision(t *testing.T) {
	ctx := context.Background()
	prefix := bytes.Repeat([]byte("x"), cloudDSHWorkspaceReadMaxBytes+41)
	first, second := []byte("ok\n"), []byte("你好\nEND")
	full := bytes.Join([][]byte{prefix, first, second}, nil)
	file := workspace.File{Path: "project/large.txt", SizeBytes: int64(len(full)), SHA256: sha256Hex(full), Mode: 0o644,
		Chunks: []workspace.Chunk{{SizeBytes: int64(len(prefix)), SHA256: sha256Hex(prefix)},
			{SizeBytes: int64(len(first)), SHA256: sha256Hex(first)}, {SizeBytes: int64(len(second)), SHA256: sha256Hex(second)}}}
	tools, _, blocks, current := newCloudDSHT08WorkspaceTools(t, []workspace.File{file}, nil, nil)
	// Do not install the unrequested prefix block; a full-file read would
	// fail. The requested UTF-8 window spans two present, verified blocks.
	blocks.data[file.Chunks[1].SHA256] = first
	blocks.data[file.Chunks[2].SHA256] = second
	start := int64(len(prefix))
	call := workspaceToolCall(t, cloudDSHWorkspaceRangeToolName, "large-range", map[string]any{
		"expected_revision": 0, "path": file.Path, "start_byte": start, "max_bytes": 8, "expected_file_sha256": file.SHA256,
	})
	result, err := tools.execute(ctx, current, call, nil, false, nil)
	if err != nil || result.Status != AgentToolSucceeded {
		t.Fatalf("pinned large file range read did not execute: status=%s err=%v output=%q", result.Status, err, result.Output)
	}
	var resultRange struct {
		Revision       int64  `json:"revision"`
		ManifestSHA256 string `json:"manifest_sha256"`
		SHA256         string `json:"sha256"`
		RangeSHA256    string `json:"range_sha256"`
		Content        string `json:"content"`
		StartByte      int64  `json:"start_byte"`
		EndByte        int64  `json:"end_byte"`
		NextStartByte  *int64 `json:"next_start_byte"`
	}
	content := "ok\n你"
	if err := json.Unmarshal([]byte(result.Output), &resultRange); err != nil || resultRange.Content != content ||
		resultRange.StartByte != start || resultRange.EndByte != start+int64(len(content)) ||
		resultRange.NextStartByte == nil || *resultRange.NextStartByte != resultRange.EndByte ||
		resultRange.Revision != 0 || !validSyncDigest(resultRange.ManifestSHA256) ||
		resultRange.SHA256 != file.SHA256 || resultRange.RangeSHA256 != sha256Hex([]byte(content)) {
		t.Fatalf("range proof does not identify exact coverage and the immutable file: %+v err=%v", resultRange, err)
	}
	if output := dshToolResultText(result); output == "" {
		t.Fatal("test received empty checkpoint payload")
	} else if replay, err := tools.execute(ctx, current, call, nil, true, &output); err != nil || replay.Output != result.Output {
		t.Fatalf("exact range read replay did not match checkpoint: %+v err=%v", replay, err)
	}
	stale := workspaceToolCall(t, cloudDSHWorkspaceRangeToolName, "stale-range", map[string]any{
		"expected_revision": 1, "path": file.Path, "start_byte": start, "max_bytes": 8, "expected_file_sha256": file.SHA256,
	})
	if rejected, err := tools.execute(ctx, current, stale, nil, false, nil); err != nil || rejected.Status != AgentToolFailed {
		t.Fatalf("range used an unbound revision: %+v err=%v", rejected, err)
	}
	current.ContextDigest = make([]byte, 32)
	if rejected, err := tools.execute(ctx, current, call, nil, false, nil); err != nil || rejected.Status != AgentToolFailed {
		t.Fatalf("range used a manifest other than the original binding: %+v err=%v", rejected, err)
	}
	missingRevision := workspaceToolCall(t, cloudDSHWorkspaceRangeToolName, "unspecified-revision", map[string]any{
		"path": file.Path, "start_byte": start, "max_bytes": 8,
	})
	if _, err := tools.execute(ctx, current, missingRevision, nil, false, nil); domain.CodeOf(err) != domain.CodeInvalidArgument {
		t.Fatalf("range accepted a missing expected revision: %v", err)
	}
}

func TestCloudDSHWorkspaceRangeGuardsUTF8AndDigest(t *testing.T) {
	ctx := context.Background()
	file := syncServiceFile("source.txt", []byte("你好\n"))
	tools, _, blocks, current := newCloudDSHT08WorkspaceTools(t, []workspace.File{file}, nil, nil)
	blocks.data[file.SHA256] = []byte("你好\n")
	run := func(start int64, expected string) (AgentToolResult, error) {
		call := workspaceToolCall(t, cloudDSHWorkspaceRangeToolName, "range-guard", map[string]any{
			"expected_revision": 0, "path": file.Path, "start_byte": start, "max_bytes": 4, "expected_file_sha256": expected,
		})
		return tools.execute(ctx, current, call, nil, false, nil)
	}
	for _, tc := range []struct {
		name  string
		start int64
		sha   string
	}{{"inside rune", 1, file.SHA256}, {"past EOF", file.SizeBytes + 1, file.SHA256}, {"changed expected file", 0, sha256Hex([]byte("other"))}} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := run(tc.start, tc.sha)
			if err != nil || got.Status != AgentToolFailed {
				t.Fatalf("unusable range produced content: status=%s err=%v output=%q", got.Status, err, got.Output)
			}
		})
	}
	got, err := run(file.SizeBytes, file.SHA256)
	var output cloudDSHWorkspaceRangeOutput
	if err != nil || got.Status != AgentToolSucceeded || json.Unmarshal([]byte(got.Output), &output) != nil ||
		output.StartByte != file.SizeBytes || output.EndByte != file.SizeBytes || output.Content != "" ||
		output.NextStartByte != nil || output.RangeSHA256 != sha256Hex(nil) {
		t.Fatalf("EOF must give an empty final verified window: %+v, %v", output, err)
	}
	blocks.data[file.SHA256] = []byte("世界\n")
	if corrupted, err := run(0, file.SHA256); err != nil || corrupted.Status != AgentToolFailed {
		t.Fatalf("unverified block produced a result: %+v err=%v", corrupted, err)
	}
}

func TestCloudDSHWorkspaceRangeIsOfferedOnlyForImmutableWorkspace(t *testing.T) {
	for _, live := range []bool{true, false} {
		definitions := cloudDSHWorkspaceToolDefinitions(3, live)
		if found := containsAgentTool(definitions, cloudDSHWorkspaceRangeToolName); found == live {
			t.Fatalf("range tool offered=%t with live=%t", found, live)
		}
		if !containsAgentTool(definitions, cloudDSHWorkspaceReadToolName) {
			t.Fatal("old read tool schema was removed")
		}
	}
}

func TestCloudDSHWorkspaceRangeBrokerRejectsMissingReadScope(t *testing.T) {
	_, store, broker, _, current := newCloudDSHT08WorkspaceBroker(t)
	expires := current.Lease.ExpiresAt
	current.Authorization = task.Authorization{Kind: "client", Scopes: []string{"task:submit"}, Version: 1, ExpiresAt: expires,
		TokenID: "t1234567", ClientInstallationID: "d1234567"}
	store.details.Task = current
	call := workspaceToolCall(t, cloudDSHWorkspaceRangeToolName, "range-deny-no-scope", map[string]any{
		"expected_revision": 0, "path": "source.txt", "start_byte": 0, "max_bytes": 16,
	})
	if _, err := broker.Execute(context.Background(), current, call); domain.CodeOf(err) != domain.CodeForbidden {
		t.Fatalf("range read without current task:read scope error=%v", err)
	}
}

func TestCloudDSHWorkspaceRangeBrokerRevalidatesPersonalScope(t *testing.T) {
	fixture, store, broker, workspaceStore, current := newCloudDSHT08WorkspaceBroker(t)
	text := []byte("range proof")
	file := syncServiceFile("source.txt", text)
	workspaceStore.snapshots[0] = []workspace.File{file}
	manifest, err := workspace.ManifestSHA256([]workspace.File{file})
	if err != nil {
		t.Fatal(err)
	}
	current.ContextDigest, err = hex.DecodeString(manifest)
	if err != nil {
		t.Fatal(err)
	}
	broker.workspaceTools.workspaces.blocks.(*syncBlockMemory).data[file.SHA256] = text
	current.Authorization = task.Authorization{Kind: "session", Version: 1, TokenID: "t1234567", ExpiresAt: current.Lease.ExpiresAt}
	store.details.Task = current
	fixture.executor.authorizer = &cloudDSHRevokingTaskAuthorizer{authorization: current.Authorization, validCalls: 1}
	call := workspaceToolCall(t, cloudDSHWorkspaceRangeToolName, "range-allowed", map[string]any{
		"expected_revision": 0, "path": file.Path, "start_byte": 0, "max_bytes": 16,
	})
	result, err := broker.Execute(context.Background(), current, call)
	var output cloudDSHWorkspaceRangeOutput
	if err != nil || result.Status != AgentToolSucceeded || json.Unmarshal([]byte(result.Output), &output) != nil || output.Content != string(text) {
		t.Fatalf("authorized bounded read not dispatched: result=%+v err=%v", result, err)
	}
	call.CallID = "range-revoked"
	if got, err := broker.Execute(context.Background(), store.details.Task, call); domain.CodeOf(err) != domain.CodeUnauthenticated ||
		got.Status == AgentToolSucceeded || store.details.Task.Usage.ToolCalls != 1 {
		t.Fatalf("stale authorization reused a range proof: result=%+v err=%v calls=%d", got, err, store.details.Task.Usage.ToolCalls)
	}
}
