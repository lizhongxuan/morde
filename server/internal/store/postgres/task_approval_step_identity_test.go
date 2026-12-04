package postgres

import (
	"bytes"
	"crypto/sha256"
	"testing"

	"morde/server/internal/app"
	"morde/server/internal/domain/task"
)

func TestStepApprovalCallBindingSeparatesMCPApprovalFromModelCall(t *testing.T) {
	revision := int64(2)
	approvalDigest := bytes.Repeat([]byte{1}, sha256.Size)
	callDigest := bytes.Repeat([]byte{2}, sha256.Size)
	pending := task.PendingRequest{WaitScope: task.WaitScopeStep, TriggerRule: task.ApprovalTriggerExternalMCPTool,
		CallID: "call-1", ToolName: "mcp_connector_tool", TaskRevision: &revision, RequestHash: approvalDigest}
	valid := app.TaskToolCallProgress{TaskRevision: revision, CallKey: pending.CallID, ToolName: "mcp_call", RequestDigest: callDigest}
	name, digest, err := stepApprovalCallBinding(app.TaskProgress{ToolCall: &valid}, &pending)
	if err != nil || name != "mcp_call" || !bytes.Equal(digest, callDigest) || bytes.Equal(digest, approvalDigest) {
		t.Fatalf("MCP model call identity = %q %x, %v", name, digest, err)
	}
	for _, tc := range []struct {
		name   string
		mutate func(*app.TaskToolCallProgress)
	}{
		{"different call", func(call *app.TaskToolCallProgress) { call.CallKey = "other" }},
		{"different revision", func(call *app.TaskToolCallProgress) { call.TaskRevision++ }},
		{"different tool", func(call *app.TaskToolCallProgress) { call.ToolName = "shell.exec" }},
		{"missing digest", func(call *app.TaskToolCallProgress) { call.RequestDigest = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			call := valid
			tc.mutate(&call)
			if _, _, err := stepApprovalCallBinding(app.TaskProgress{ToolCall: &call}, &pending); err == nil {
				t.Fatal("mismatched model call was accepted")
			}
		})
	}
	if _, _, err := stepApprovalCallBinding(app.TaskProgress{}, &pending); err == nil {
		t.Fatal("missing model call was accepted")
	}
	nonMCP := pending
	nonMCP.ToolName = "file.write"
	if _, _, err := stepApprovalCallBinding(app.TaskProgress{ToolCall: &valid}, &nonMCP); err == nil {
		t.Fatal("MCP model call was bound to an unrelated action")
	}
}
