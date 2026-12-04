package worker

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"

	"morde/server/internal/app"
)

func TestCloudDSHDeferredGateMarkerRoundTripAndCallBinding(t *testing.T) {
	arguments := []byte(`{"question":"Which region?"}`)
	request := struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}{Name: "ask_user", Arguments: arguments}
	encoded, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256(encoded)
	gate := &app.AgentToolDeferredGate{RequestID: "r1234567", RequestVersion: 3, RequestKind: "clarification",
		TaskRevision: 5, StepID: "s1234567", CallID: "call_123", ToolName: "ask_user",
		RequestHash: hash[:], OperationKey: app.AgentOperationKey("call_123")}
	output, err := cloudDSHDeferredGateMarkerOutput(gate, "This clarification is waiting for your response.")
	if err != nil {
		t.Fatal(err)
	}
	parsed, human, err := parseCloudDSHDeferredGateMarker(output)
	if err != nil || human != "This clarification is waiting for your response." ||
		parsed.RequestID != gate.RequestID || parsed.RequestVersion != gate.RequestVersion || parsed.RequestKind != gate.RequestKind ||
		parsed.TaskRevision != gate.TaskRevision || parsed.StepID != gate.StepID || parsed.CallID != gate.CallID ||
		parsed.ToolName != gate.ToolName || parsed.OperationKey != gate.OperationKey || parsed.OperationID != "" {
		t.Fatalf("parsed gate = %#v, human=%q, err=%v", parsed, human, err)
	}
	if !cloudDSHDeferredGateMarkerMatchesCall(parsed, "call_123", "ask_user", arguments) ||
		cloudDSHDeferredGateMarkerMatchesCall(parsed, "call_other", "ask_user", arguments) ||
		cloudDSHDeferredGateMarkerMatchesCall(parsed, "call_123", "morde_other", arguments) {
		t.Fatal("deferred marker call binding did not enforce exact call identity")
	}
}

func TestCloudDSHDeferredGateMarkerRejectsMalformedMetadata(t *testing.T) {
	hash := sha256.Sum256([]byte(`{"name":"file_write","arguments":{}}`))
	gate := &app.AgentToolDeferredGate{RequestID: "r1234567", RequestVersion: 1, RequestKind: "approval",
		TaskRevision: 2, StepID: "s1234567", CallID: "call_123", ToolName: "file_write",
		RequestHash: hash[:], OperationKey: app.AgentOperationKey("call_123")}
	output, err := cloudDSHDeferredGateMarkerOutput(gate, "Waiting for approval.")
	if err != nil {
		t.Fatal(err)
	}
	mutations := []string{
		strings.Replace(output, `"request_version":1`, `"request_version":0`, 1),
		strings.Replace(output, `"request_kind":"approval"`, `"request_kind":"other"`, 1),
		strings.Replace(output, `"operation_key":"agent:`, `"operation_key":"wrong:`, 1),
		strings.Replace(output, `"request_id":"r1234567"`, `"request_id":"r1234567","request_id":"r1234567"`, 1),
		strings.Replace(output, `"request_id":"r1234567"`, ` "request_id":"r1234567"`, 1),
		strings.Replace(output, "\nWaiting for approval.", "", 1),
	}
	for index, mutated := range mutations {
		if _, _, err := parseCloudDSHDeferredGateMarker(mutated); err == nil {
			t.Fatalf("mutation %d was accepted: %q", index, mutated)
		}
	}
	if _, _, err := parseCloudDSHDeferredGateMarker(output + "\nextra"); err == nil {
		t.Fatal("marker with additional output line unexpectedly parsed")
	}
	if cloudDSHDeferredGateMarkerMatchesCall(gate, "call_123", "file_write", []byte(`{"different":true}`)) {
		t.Fatal("marker accepted a different operation request hash")
	}
}

func TestCloudDSHGateResolutionFrameUsesExactDurableCallIdentity(t *testing.T) {
	identity := cloudDSHIdentity{TaskID: "q1234567", OwnerID: "u1234567", AgentID: "agent_123",
		SessionID: "session_123", Generation: 2, AuthorizationVersion: 4}
	hash := sha256.Sum256([]byte("exact operation"))
	resolution := app.AgentTaskGateResolution{TaskID: identity.TaskID, OwnerID: identity.OwnerID, TaskRevision: 7,
		AuthorizationVersion: identity.AuthorizationVersion, RequestID: "r1234567", RequestVersion: 3,
		Kind: "approval", Decision: "approve", StepID: "s1234567", CallID: "call_123", ToolName: "file_write",
		RequestHash: hash[:], OperationKey: app.AgentOperationKey("call_123"), OperationID: "o1234567"}
	frame, err := cloudDSHGateResolutionFrame(identity, resolution, app.AgentToolResult{
		Status: app.AgentToolSucceeded, Output: "written",
	})
	if err != nil {
		t.Fatal(err)
	}
	if frame["decision"] != "approved" || frame["result_status"] != "succeeded" ||
		frame["task_id"] != identity.TaskID || frame["session_id"] != identity.SessionID ||
		frame["request_id"] != resolution.RequestID || frame["request_version"] != resolution.RequestVersion ||
		frame["request_hash"] != hex.EncodeToString(hash[:]) || frame["state_version"] != resolution.RequestVersion {
		t.Fatalf("gate resolution frame lost its durable binding: %#v", frame)
	}
	if _, err := cloudDSHGateResolutionFrame(identity, resolution, app.AgentToolResult{Status: app.AgentToolUnknown}); err == nil {
		t.Fatal("unknown operation outcome was sent as a gate resolution")
	}
}
