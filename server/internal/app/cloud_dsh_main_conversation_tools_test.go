package app

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestMainConversationPublicWebReusesSafeFixedAdapter(t *testing.T) {
	client := &cloudDSHMCPClientStub{result: MCPConnectorToolResult{Text: []string{"Title: Public documentation\nURL: https://example.test/source"}}}
	taskBroker, _, _ := newBuiltinSearchFixture(t, client)
	tools := MainConversationBuiltinWebTools(taskBroker)
	if len(tools) != 2 {
		t.Fatalf("web tool count = %d", len(tools))
	}
	search := tools[0]
	call := ModelToolCall{CallID: "public_call", Name: "morde_web_search", Arguments: `{"query":"official documentation"}`}
	result, err := search.Execute(context.Background(), ConversationRouteClaim{}, call)
	if err != nil || result.Status != AgentToolSucceeded || client.callCalls != 1 || client.lastTool != "searxng_web_search" ||
		!strings.Contains(result.Output, "https://example.test/source") {
		t.Fatalf("search result=%+v calls=%d remote=%s err=%v", result, client.callCalls, client.lastTool, err)
	}
	call.Arguments = `{"query":"Bearer sk-abcdefghijklmnopqrstuvwxyz0123456789"}`
	denied, err := search.Execute(context.Background(), ConversationRouteClaim{}, call)
	if err != nil || denied.Status != AgentToolFailed || client.callCalls != 1 || strings.Contains(denied.Output, "abcdefghijklmnopqrstuvwxyz") {
		t.Fatalf("sensitive query denial=%+v calls=%d err=%v", denied, client.callCalls, err)
	}
	unconfigured := MainConversationBuiltinWebTools(nil)[0]
	call.Arguments = `{"query":"public information"}`
	missing, err := unconfigured.Execute(context.Background(), ConversationRouteClaim{}, call)
	if err != nil || missing.Status != AgentToolFailed || !strings.Contains(missing.Output, "not configured") {
		t.Fatalf("missing provider result=%+v err=%v", missing, err)
	}
	client.err = errors.New("sensitive upstream detail")
	failed, err := search.Execute(context.Background(), ConversationRouteClaim{}, call)
	if err != nil || failed.Status != AgentToolUnknown || strings.Contains(failed.Output, "sensitive upstream detail") {
		t.Fatalf("upstream error=%+v err=%v", failed, err)
	}
}

func TestMainConversationPublicWebRejectsCommonSensitiveInputsBeforeEgress(t *testing.T) {
	client := &cloudDSHMCPClientStub{result: MCPConnectorToolResult{Text: []string{"public result"}}}
	taskBroker, _, _ := newBuiltinSearchFixture(t, client)
	tools := MainConversationBuiltinWebTools(taskBroker)
	tests := []struct {
		name      string
		tool      MainConversationTool
		arguments string
	}{
		{"email", tools[0], `{"query":"find account name@example.test"}`},
		{"phone", tools[0], `{"query":"联系 13800138000"}`},
		{"identity", tools[0], `{"query":"身份证 11010519491231002X"}`},
		{"labelled address", tools[0], `{"query":"家庭住址：某市某街一号"}`},
		{"credential field", tools[0], `{"query":"password=exampleSecret123"}`},
		{"encoded credential", tools[0], `{"query":"cGFzc3dvcmQ9ZXhhbXBsZVNlY3JldDEyMw=="}`},
		{"encoded url privacy", tools[1], `{"url":"https://example.test/find?email=name%2540example.test"}`},
		{"encoded url secret", tools[1], `{"url":"https://example.test/find?q=password%253DexampleSecret123"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			call := ModelToolCall{CallID: "privacy_call", Name: tt.tool.Definition().ModelTool.Name, Arguments: tt.arguments}
			result, err := tt.tool.Execute(context.Background(), ConversationRouteClaim{}, call)
			if err != nil || result.Status != AgentToolFailed || client.callCalls != 0 || strings.Contains(result.Output, tt.arguments) {
				t.Fatalf("denial=%+v upstream calls=%d err=%v", result, client.callCalls, err)
			}
		})
	}
	result, err := tools[1].Execute(context.Background(), ConversationRouteClaim{}, ModelToolCall{
		CallID: "public_read", Name: cloudDSHWebReadToolName, Arguments: `{"url":"https://example.test/public?edition=2026"}`,
	})
	if err != nil || result.Status != AgentToolSucceeded || client.callCalls != 1 {
		t.Fatalf("public request=%+v upstream calls=%d err=%v", result, client.callCalls, err)
	}
}

func TestMainConversationToolDeferredClarificationRequiresExactGateMetadata(t *testing.T) {
	callID := "call_ask_user_1"
	valid := AgentToolResult{Status: AgentToolDeferred, Output: "Waiting for your answer.", DeferredGate: &AgentToolDeferredGate{
		RequestID: "r1234567", RequestVersion: 1, RequestKind: "clarification", TaskRevision: 0,
		StepID: mainConversationTurnGateStepID, CallID: callID, ToolName: agentAskUserToolName,
		RequestHash: make([]byte, sha256.Size), OperationKey: AgentOperationKey(callID),
	}}
	if !validMainConversationToolResult(valid) {
		t.Fatal("valid checkpoint-bound clarification was rejected")
	}
	for name, mutate := range map[string]func(*AgentToolResult){
		"wrong call":             func(result *AgentToolResult) { result.DeferredGate.CallID = "another_call" },
		"wrong tool":             func(result *AgentToolResult) { result.DeferredGate.ToolName = "create_task" },
		"wrong revision":         func(result *AgentToolResult) { result.DeferredGate.TaskRevision = 1 },
		"wrong step":             func(result *AgentToolResult) { result.DeferredGate.StepID = "s1234567" },
		"wrong operation key":    func(result *AgentToolResult) { result.DeferredGate.OperationKey = "agent:wrong" },
		"missing request hash":   func(result *AgentToolResult) { result.DeferredGate.RequestHash = nil },
		"unexpected image":       func(result *AgentToolResult) { result.Images = []ModelImage{{}} },
		"unexpected side effect": func(result *AgentToolResult) { result.ExternalID = "external" },
		"missing gate metadata":  func(result *AgentToolResult) { result.DeferredGate = nil },
	} {
		t.Run(name, func(t *testing.T) {
			result := valid
			gate := *valid.DeferredGate
			gate.RequestHash = append([]byte(nil), valid.DeferredGate.RequestHash...)
			result.DeferredGate = &gate
			mutate(&result)
			if validMainConversationToolResult(result) {
				t.Fatal("invalid deferred clarification was accepted")
			}
		})
	}
}

func TestRenderMainConversationToolResultMatchesDeferredCheckpointText(t *testing.T) {
	callID := "call_ask_user_1"
	gate := &AgentToolDeferredGate{RequestID: "r1234567", RequestVersion: 2, RequestKind: "clarification",
		TaskRevision: 0, StepID: mainConversationTurnGateStepID, CallID: callID, ToolName: agentAskUserToolName,
		RequestHash: make([]byte, sha256.Size), OperationKey: AgentOperationKey(callID)}
	deferred := AgentToolResult{Status: AgentToolDeferred, Output: "This conversation is waiting for the user's answer.", DeferredGate: gate}
	rendered, err := RenderMainConversationToolResult(deferred)
	if err != nil {
		t.Fatal(err)
	}
	line, body, found := strings.Cut(rendered, "\n")
	if !found || !strings.HasPrefix(line, mainConversationDeferredGateMarkerPrefix) || body != deferred.Output {
		t.Fatalf("deferred rendering = %q", rendered)
	}
	var marker mainConversationDeferredGateMarker
	if err := json.Unmarshal([]byte(strings.TrimPrefix(line, mainConversationDeferredGateMarkerPrefix)), &marker); err != nil ||
		marker.RequestID != gate.RequestID || marker.RequestVersion != gate.RequestVersion || marker.RequestKind != gate.RequestKind ||
		marker.TaskRevision != gate.TaskRevision || marker.StepID != gate.StepID || marker.CallID != gate.CallID ||
		marker.ToolName != gate.ToolName || marker.OperationKey != gate.OperationKey || marker.OperationID != gate.OperationID {
		t.Fatalf("deferred rendering marker=%+v err=%v", marker, err)
	}
	failed, err := RenderMainConversationToolResult(AgentToolResult{Status: AgentToolFailed, Output: "rejected"})
	if err != nil || failed != "Tool failed: rejected" {
		t.Fatalf("failed rendering = %q err=%v", failed, err)
	}
	plain, err := RenderMainConversationToolResult(AgentToolResult{Status: AgentToolSucceeded, Output: "answer"})
	if err != nil || plain != "answer" {
		t.Fatalf("succeeded rendering = %q err=%v", plain, err)
	}
}
