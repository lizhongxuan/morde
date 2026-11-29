package app

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
)

func TestGitHubScopedConnectorRejectsOutsideSelectedRepository(t *testing.T) {
	for _, test := range []struct {
		name, arguments string
		allowed         bool
	}{
		{"get_latest_release", `{"owner":"ACME","repo":"Demo"}`, true},
		{"list_releases", `{"owner":"acme","repo":"demo"}`, true},
		{"pull_request_read", `{"owner":"acme","repo":"demo","method":"get","pullNumber":42}`, true},
		{"list_pull_requests", `{"owner":"acme","repo":"elsewhere"}`, false},
		{"get_latest_release", `{"owner":"acme/demo","repo":""}`, false},
		{"get_latest_release", `{"owner":" acme","repo":"demo"}`, false},
		{"get_latest_release", `{"owner":"acme","repo":"demo","Owner":"other"}`, false},
		{"get_latest_release", `{"owner":"other","owner":"acme","repo":"demo"}`, false},
		{"get_release_by_tag", `{"owner":"acme","repo":"demo/../elsewhere"}`, false},
		{"merge_pull_request", `{"owner":"acme","repo":"demo"}`, false},
		{"search_pull_requests", `{"query":"repo:acme/elsewhere"}`, false},
	} {
		connector := MCPConnectorRecord{EndpointURL: githubMCPScopedEndpoint, GitHubRepository: "acme/demo"}
		err := authorizeGitHubMCPRepository(connector, test.name, []byte(test.arguments))
		if test.allowed != (err == nil) || err != nil && domain.CodeOf(err) != domain.CodeForbidden {
			t.Errorf("authorize %s %s = %v, allowed=%t", test.name, test.arguments, err, test.allowed)
		}
	}
	if scope, err := githubMCPRepositoryScope(githubMCPScopedEndpoint, " ACME/Demo "); err != nil || scope != "acme/demo" {
		t.Fatalf("canonical scope=%q err=%v", scope, err)
	}
	for _, scope := range []string{"acme/..", "acme/%64emo", "acme//demo", "acme-/_demo", "https://github.com/acme/demo"} {
		if _, err := githubMCPRepositoryScope(githubMCPScopedEndpoint, scope); err == nil {
			t.Errorf("invalid scope accepted: %q", scope)
		}
	}
	if _, err := githubMCPRepositoryScope("https://mcp.example.test/", "acme/demo"); err == nil {
		t.Fatal("scope accepted on an unrelated endpoint")
	}
}

func TestGitHubScopedMCPBrokerReadsReleaseAndStopsAfterRevocation(t *testing.T) {
	const argumentsSchema = `{"type":"object","properties":{"owner":{"type":"string"},"repo":{"type":"string"}},"required":["owner","repo"],"additionalProperties":false}`
	ctx := context.Background()
	client := &recordingSelectedMCPClient{cloudDSHMCPClientStub: &cloudDSHMCPClientStub{
		tools: []MCPConnectorToolDefinition{
			{Name: "get_latest_release", InputSchema: json.RawMessage(argumentsSchema)},
			{Name: "list_pull_requests", InputSchema: json.RawMessage(argumentsSchema)},
			{Name: "merge_pull_request", InputSchema: json.RawMessage(argumentsSchema)},
			{Name: "search_repositories", InputSchema: json.RawMessage(argumentsSchema)},
		},
		result: MCPConnectorToolResult{StructuredContent: json.RawMessage(`{"tag_name":"v1.2","html_url":"https://github.com/acme/demo/releases/tag/v1.2","body":"Fixes #42 and #71"}`)},
	}}
	broker, store, claimed := selectedMCPTestFixture(t, client)
	connector := store.values["k1234567"]
	connector.EndpointURL, connector.GitHubRepository = githubMCPScopedEndpoint, "acme/demo"
	store.values["k1234567"] = connector
	catalog, err := broker.Execute(ctx, claimed, ModelToolCall{CallID: "scoped-discover", Name: cloudDSHMCPDiscoverToolName,
		Arguments: `{"connector_id":"k1234567"}`})
	if err != nil || catalog.Status != AgentToolSucceeded || !strings.Contains(catalog.Output, "Authorized repository: acme/demo") ||
		strings.Contains(catalog.Output, "merge_pull_request") || strings.Contains(catalog.Output, "search_repositories") ||
		client.listHeaders.Get(githubMCPToolsHeader) != githubMCPScopedTools || client.listHeaders.Get(githubMCPReadonlyHeader) != "true" {
		t.Fatalf("discovery did not publish the scoped catalogue: %+v err=%v", catalog, err)
	}
	remote := func(id, name, args string) ModelToolCall {
		return selectedMCPCallForTest(t, id, "k1234567", name, args)
	}
	for _, test := range []struct{ id, tool, args string }{
		{"cross-repo", "get_latest_release", `{"owner":"acme","repo":"other"}`},
		{"write", "merge_pull_request", `{"owner":"acme","repo":"demo"}`},
	} {
		result, err := broker.Execute(ctx, claimed, remote(test.id, test.tool, test.args))
		if err != nil || result.Status != AgentToolFailed || client.callCalls != 0 || len(store.operations) != 0 {
			t.Fatalf("%s crossed connector boundary: %+v err=%v remote=%d operations=%d", test.id, result, err, client.callCalls, len(store.operations))
		}
	}
	read := remote("release-read", "get_latest_release", `{"owner":"acme","repo":"demo"}`)
	pending, err := broker.Execute(ctx, claimed, read)
	if err != nil || pending.Status != AgentToolNeedsUser || client.callCalls != 0 {
		t.Fatalf("expected broker confirmation before read: %+v err=%v", pending, err)
	}
	resumeCloudDSHMCPApproval(t, store, task.PendingDecisionApprove)
	finished, err := broker.Execute(ctx, store.details.Task, read)
	if err != nil || finished.Status != AgentToolSucceeded || client.callCalls != 1 ||
		client.lastTool != "get_latest_release" || !strings.Contains(finished.Output, "https://github.com/acme/demo/releases/tag/v1.2") ||
		client.callHeaders.Get(githubMCPToolsHeader) != githubMCPScopedTools {
		t.Fatalf("scoped release read did not return signed-off evidence: %+v err=%v", finished, err)
	}
	now := time.Now().UTC()
	store.grants[0].RevokedAt = &now
	after, err := broker.Execute(ctx, store.details.Task, remote("revoked-read", "list_pull_requests", `{"owner":"acme","repo":"demo"}`))
	if err != nil || after.Status != AgentToolFailed || client.callCalls != 1 {
		t.Fatalf("revoked connector reached provider: %+v err=%v calls=%d", after, err, client.callCalls)
	}
}

func TestGitHubScopedMCPBrokerPullRequestReadDoesNotLeakProviderErrors(t *testing.T) {
	for _, tc := range []struct {
		name   string
		result MCPConnectorToolResult
		want   AgentToolResultStatus
	}{
		{"source", MCPConnectorToolResult{StructuredContent: json.RawMessage(`{"number":42,"html_url":"https://github.com/acme/demo/pull/42","title":"Fix example"}`)}, AgentToolSucceeded},
		{"provider denial", MCPConnectorToolResult{IsError: true, Text: []string{"provider-diagnostic-should-not-reach-model"}}, AgentToolFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const schema = `{"type":"object","properties":{"owner":{"type":"string"},"repo":{"type":"string"},"method":{"type":"string"},"pullNumber":{"type":"integer"}},"required":["owner","repo","method","pullNumber"],"additionalProperties":false}`
			ctx := context.Background()
			client := &recordingSelectedMCPClient{cloudDSHMCPClientStub: &cloudDSHMCPClientStub{
				tools: []MCPConnectorToolDefinition{{Name: "pull_request_read", InputSchema: json.RawMessage(schema)}}, result: tc.result,
			}}
			broker, store, claimed := selectedMCPTestFixture(t, client)
			connector := store.values["k1234567"]
			connector.EndpointURL, connector.GitHubRepository = githubMCPScopedEndpoint, "acme/demo"
			store.values["k1234567"] = connector
			discoverSelectedMCPForTest(t, broker, claimed, "k1234567")
			call := selectedMCPCallForTest(t, "pr-"+tc.name, "k1234567", "pull_request_read", `{"owner":"acme","repo":"demo","method":"get","pullNumber":42}`)
			pending, err := broker.Execute(ctx, claimed, call)
			if err != nil || pending.Status != AgentToolNeedsUser {
				t.Fatalf("missing PR approval: %+v err=%v", pending, err)
			}
			resumeCloudDSHMCPApproval(t, store, task.PendingDecisionApprove)
			got, err := broker.Execute(ctx, store.details.Task, call)
			if err != nil || got.Status != tc.want || client.callCalls != 1 ||
				strings.Contains(got.Output, "provider-diagnostic-should-not-reach-model") ||
				strings.Contains(got.Output, "https://github.com/acme/demo/pull/42") != (tc.want == AgentToolSucceeded) {
				t.Fatalf("PR evidence did not match provider status: result=%+v err=%v calls=%d", got, err, client.callCalls)
			}
			for _, operation := range store.operations {
				if strings.Contains(operation.Result, "provider-diagnostic-should-not-reach-model") {
					t.Fatal("provider error text was persisted")
				}
			}
		})
	}
}
