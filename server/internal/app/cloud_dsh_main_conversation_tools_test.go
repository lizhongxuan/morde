package app

import (
	"context"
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
