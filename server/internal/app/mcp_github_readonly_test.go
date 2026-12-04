package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
	"morde/server/internal/domain/workspace"
)

const githubLegacyCommitSchema = `{"type":"object","properties":{"owner":{"type":"string"},"repo":{"type":"string"},"sha":{"type":"string"},"include_diff":{"type":"boolean"}},"required":["owner","repo","sha"]}`
const githubModernCommitSchema = `{"type":"object","properties":{"owner":{"type":"string"},"repo":{"type":"string"},"sha":{"type":"string"},"detail":{"type":"string","enum":["none","stats","full_patch"]}},"required":["owner","repo","sha"]}`

func TestGitHubScopedConnectorRejectsOutsideSelectedRepository(t *testing.T) {
	for _, test := range []struct {
		name, arguments string
		allowed         bool
	}{
		{"get_latest_release", `{"owner":"ACME","repo":"Demo"}`, true},
		{"list_releases", `{"owner":"acme","repo":"demo"}`, true},
		{"pull_request_read", `{"owner":"acme","repo":"demo","method":"get","pullNumber":42}`, true},
		{"issue_read", `{"owner":"acme","repo":"demo","method":"get","issue_number":413}`, true},
		{"issue_read", `{"owner":"acme","repo":"demo","method":"get_comments","issue_number":413}`, false},
		{"get_commit", `{"owner":"acme","repo":"demo","sha":"2e9d26c8c37aae03e3f9d4e90b7116f5accb7cab","include_diff":false}`, true},
		{"get_commit", `{"owner":"acme","repo":"demo","sha":"2e9d26c8c37aae03e3f9d4e90b7116f5accb7cab","detail":"none"}`, true},
		{"get_commit", `{"owner":"acme","repo":"demo","sha":"2e9d26c8c37aae03e3f9d4e90b7116f5accb7cab","detail":"full_patch"}`, false},
		{"get_commit", `{"owner":"acme","repo":"demo","sha":"2e9d26c8c37aae03e3f9d4e90b7116f5accb7cab","include_diff":null}`, false},
		{"get_commit", `{"owner":"acme","repo":"demo","sha":"2e9d26c8c37aae03e3f9d4e90b7116f5accb7cab","include_diff":false,"detail":"none"}`, false},
		{"get_commit", `{"owner":"acme","repo":"demo","sha":"release/v1.0.5","include_diff":false}`, false},
		{"get_repository_tree", `{"owner":"acme","repo":"demo","tree_sha":"2e9d26c8c37aae03e3f9d4e90b7116f5accb7cab"}`, true},
		{"get_repository_tree", `{"owner":"acme","repo":"demo","tree_sha":"2e9d26c8c37aae03e3f9d4e90b7116f5accb7cab","recursive":true}`, true},
		{"get_repository_tree", `{"owner":"acme","repo":"demo","tree_sha":"2e9d26c8c37aae03e3f9d4e90b7116f5accb7cab","recursive":false}`, true},
		{"get_repository_tree", `{"owner":"acme","repo":"demo","tree_sha":"2e9d26c8c37aae03e3f9d4e90b7116f5accb7cab","recursive":"true"}`, false},
		{"get_repository_tree", `{"owner":"acme","repo":"demo","tree_sha":"2e9d26c8c37aae03e3f9d4e90b7116f5accb7cab","recursive":null}`, false},
		{"get_repository_tree", `{"owner":"acme","repo":"demo","tree_sha":"2e9d26c8c37aae03e3f9d4e90b7116f5accb7cab","path_filter":"src"}`, false},
		{"get_repository_tree", `{"owner":"acme","repo":"demo","tree_sha":"main"}`, false},
		{"get_file_contents", `{"owner":"acme","repo":"demo","path":"flag.go","ref":"2e9d26c8c37aae03e3f9d4e90b7116f5accb7cab"}`, true},
		{"get_file_contents", `{"owner":"acme","repo":"demo","path":"flag.go","ref":"main"}`, false},
		{"get_file_contents", `{"owner":"acme","repo":"demo","path":"../other/secret.go","ref":"2e9d26c8c37aae03e3f9d4e90b7116f5accb7cab"}`, false},
		{"list_pull_requests", `{"owner":"acme","repo":"elsewhere"}`, false},
		{"get_latest_release", `{"owner":"acme/demo","repo":""}`, false},
		{"get_latest_release", `{"owner":" acme","repo":"demo"}`, false},
		{"get_latest_release", `{"owner":"acme","repo":"demo","Owner":"other"}`, false},
		{"get_latest_release", `{"owner":"other","owner":"acme","repo":"demo"}`, false},
		{"get_release_by_tag", `{"owner":"acme","repo":"demo/../elsewhere"}`, false},
		{"merge_pull_request", `{"owner":"acme","repo":"demo"}`, false},
		{"create_issue", `{"owner":"acme","repo":"demo","title":"write"}`, false},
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

func TestGitHubScopedMCPCatalogAndFixedSourceReads(t *testing.T) {
	const originalSchema = `{"type":"object","properties":{"owner":{"type":"string"},"repo":{"type":"string"}},"required":["owner","repo"],"additionalProperties":false}`
	tools := []MCPConnectorToolDefinition{
		{Name: "issue_read", InputSchema: json.RawMessage(originalSchema)},
		{Name: "get_commit", InputSchema: json.RawMessage(githubLegacyCommitSchema)},
		{Name: "get_repository_tree", InputSchema: json.RawMessage(originalSchema)},
		{Name: "get_file_contents", InputSchema: json.RawMessage(originalSchema)},
		{Name: "issue_write", InputSchema: json.RawMessage(originalSchema)},
	}
	connector := MCPConnectorRecord{EndpointURL: githubMCPScopedEndpoint, GitHubRepository: "acme/demo"}
	filtered := filterScopedGitHubMCPTools(connector, tools)
	if len(filtered) != 4 {
		t.Fatalf("scoped catalogue has %d tools, want 4", len(filtered))
	}
	for _, tool := range filtered {
		if !strings.Contains(tool.Description, "acme/demo") || !strings.Contains(string(tool.InputSchema), "additionalProperties") ||
			strings.Contains(string(tool.InputSchema), `"properties":{"owner":{"type":"string"},"repo"`) {
			t.Errorf("scoped tool does not publish a constrained input contract: %+v", tool)
		}
	}
	if githubMCPConnectorHeaders(connector, nil).Get(githubMCPToolsHeader) != githubMCPScopedTools {
		t.Fatal("repository-scoped connector did not request the expanded read-only allowlist")
	}

	for _, test := range []struct {
		tool, arguments string
	}{
		{"issue_read", `{"owner":"acme","repo":"demo","method":"get_comments","issue_number":413}`},
		{"get_commit", `{"owner":"acme","repo":"demo","sha":"main","include_diff":false}`},
		{"get_repository_tree", `{"owner":"acme","repo":"demo","tree_sha":"refs/heads/main"}`},
		{"get_file_contents", `{"owner":"acme","repo":"demo","path":"flag.go","ref":"main"}`},
		{"get_file_contents", `{"owner":"acme","repo":"elsewhere","path":"flag.go","ref":"2e9d26c8c37aae03e3f9d4e90b7116f5accb7cab"}`},
		{"issue_write", `{"owner":"acme","repo":"demo","title":"write"}`},
	} {
		if err := authorizeGitHubMCPRepository(connector, test.tool, []byte(test.arguments)); err == nil || domain.CodeOf(err) != domain.CodeForbidden {
			t.Errorf("unsafe scoped call %s %s returned %v", test.tool, test.arguments, err)
		}
	}
}

func TestGitHubScopedCommitSchemaFollowsDiscoveredMetadataMode(t *testing.T) {
	connector := MCPConnectorRecord{EndpointURL: githubMCPScopedEndpoint, GitHubRepository: "acme/demo"}
	unsupported := `{"type":"object","properties":{"owner":{"type":"string"},"repo":{"type":"string"},"sha":{"type":"string"},"detail":{"type":"string","enum":["full_patch"]}}}`
	for _, tc := range []struct {
		name, input, want, forbidden string
		count                        int
	}{
		{"modern", githubModernCommitSchema, `"detail"`, `"include_diff"`, 1},
		{"legacy", githubLegacyCommitSchema, `"include_diff"`, `"detail"`, 1},
		{"unsupported", unsupported, "", "", 0},
		{"unknown", `{"type":"object"}`, "", "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tools := filterScopedGitHubMCPTools(connector, []MCPConnectorToolDefinition{{Name: "get_commit", InputSchema: json.RawMessage(tc.input)}})
			if len(tools) != tc.count {
				t.Fatalf("filtered tools = %+v, want %d", tools, tc.count)
			}
			if tc.count != 0 && (!strings.Contains(string(tools[0].InputSchema), tc.want) || strings.Contains(string(tools[0].InputSchema), tc.forbidden)) {
				t.Fatalf("commit input schema does not reflect discovered metadata mode: %s", tools[0].InputSchema)
			}
		})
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

func TestGitHubScopedMCPBrokerReadsIssueAndPinnedSource(t *testing.T) {
	const genericSchema = `{"type":"object","properties":{"owner":{"type":"string"},"repo":{"type":"string"}},"required":["owner","repo"],"additionalProperties":false}`
	client := &recordingSelectedMCPClient{cloudDSHMCPClientStub: &cloudDSHMCPClientStub{
		tools: []MCPConnectorToolDefinition{
			{Name: "issue_read", InputSchema: json.RawMessage(genericSchema)},
			{Name: "get_commit", InputSchema: json.RawMessage(githubLegacyCommitSchema)},
			{Name: "get_repository_tree", InputSchema: json.RawMessage(genericSchema)},
			{Name: "get_file_contents", InputSchema: json.RawMessage(genericSchema)},
			{Name: "issue_write", InputSchema: json.RawMessage(genericSchema)},
		},
		result: MCPConnectorToolResult{StructuredContent: json.RawMessage(`{"number":413,"title":"Example issue","html_url":"https://github.com/acme/demo/issues/413"}`)},
	}}
	broker, store, claimed := selectedMCPTestFixture(t, client)
	connector := store.values["k1234567"]
	connector.EndpointURL, connector.GitHubRepository = githubMCPScopedEndpoint, "acme/demo"
	store.values["k1234567"] = connector

	catalog, err := broker.Execute(context.Background(), claimed, ModelToolCall{CallID: "scoped-source-discover", Name: cloudDSHMCPDiscoverToolName,
		Arguments: `{"connector_id":"k1234567"}`})
	if err != nil || catalog.Status != AgentToolSucceeded || !strings.Contains(catalog.Output, "issue_read") ||
		!strings.Contains(catalog.Output, "get_file_contents") || strings.Contains(catalog.Output, "issue_write") {
		t.Fatalf("scoped issue/source tools were not projected: %+v err=%v", catalog, err)
	}
	var exposed struct {
		LocalTools []MCPConnectorToolDefinition `json:"local_tools"`
	}
	if err := json.Unmarshal([]byte(catalog.Output), &exposed); err != nil || len(exposed.LocalTools) != 1 ||
		exposed.LocalTools[0].Name != cloudDSHMCPResolveIssueBaselineToolName ||
		!json.Valid(exposed.LocalTools[0].InputSchema) || !strings.Contains(string(exposed.LocalTools[0].InputSchema), `"source_reads"`) ||
		!strings.Contains(string(exposed.LocalTools[0].InputSchema), `"call_id"`) {
		t.Fatalf("local baseline resolver contract is not discoverable: %+v, %v", exposed.LocalTools, err)
	}
	var pinned []MCPConnectorToolDefinition
	if err := json.Unmarshal(store.grants[0].ToolSchema, &pinned); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"issue_read", "get_commit", "get_repository_tree", "get_file_contents"} {
		found := false
		for _, tool := range pinned {
			found = found || tool.Name == name
		}
		if !found {
			t.Fatalf("pinned schema omitted %s", name)
		}
	}
	for _, tool := range pinned {
		if tool.Name == cloudDSHMCPResolveIssueBaselineToolName {
			t.Fatal("local baseline resolver was included in the remote connector schema")
		}
	}
	if local := githubIssueBaselineLocalTools(connector, pinned[:len(pinned)-1]); len(local) != 0 {
		t.Fatal("baseline resolver was exposed without all required remote tools")
	}

	invalid := selectedMCPCallForTest(t, "floating-source", "k1234567", "get_file_contents",
		`{"owner":"acme","repo":"demo","path":"flag.go","ref":"main"}`)
	refused, err := broker.Execute(context.Background(), claimed, invalid)
	if err != nil || refused.Status != AgentToolFailed || client.callCalls != 0 || len(store.operations) != 0 {
		t.Fatalf("floating source ref reached authorization or provider: result=%+v err=%v calls=%d operations=%d",
			refused, err, client.callCalls, len(store.operations))
	}

	issue := selectedMCPCallForTest(t, "issue-read-413", "k1234567", "issue_read",
		`{"method":"get","owner":"acme","repo":"demo","issue_number":413}`)
	pending, err := broker.Execute(context.Background(), claimed, issue)
	if err != nil || pending.Status != AgentToolNeedsUser || client.callCalls != 0 {
		t.Fatalf("issue read bypassed exact-call approval: %+v err=%v calls=%d", pending, err, client.callCalls)
	}
	resumeCloudDSHMCPApproval(t, store, task.PendingDecisionApprove)
	result, err := broker.Execute(context.Background(), store.details.Task, issue)
	if err != nil || result.Status != AgentToolSucceeded || client.callCalls != 1 || client.lastTool != "issue_read" ||
		!strings.Contains(result.Output, "Example issue") || client.callHeaders.Get(githubMCPToolsHeader) != githubMCPScopedTools {
		t.Fatalf("approved issue read did not return scoped result: %+v err=%v calls=%d", result, err, client.callCalls)
	}

	const commitSHA = "2e9d26c8c37aae03e3f9d4e90b7116f5accb7cab"
	source := selectedMCPCallForTest(t, "source-read-v1", "k1234567", "get_file_contents",
		`{"owner":"acme","repo":"demo","path":"flag.go","ref":"`+commitSHA+`"}`)
	pending, err = broker.Execute(context.Background(), store.details.Task, source)
	if err != nil || pending.Status != AgentToolNeedsUser || client.callCalls != 1 {
		t.Fatalf("fixed source read bypassed exact-call approval: %+v err=%v calls=%d", pending, err, client.callCalls)
	}
	resumeCloudDSHMCPApproval(t, store, task.PendingDecisionApprove)
	result, err = broker.Execute(context.Background(), store.details.Task, source)
	if err != nil || result.Status != AgentToolSucceeded || client.callCalls != 2 || client.lastTool != "get_file_contents" ||
		!strings.Contains(string(client.lastRequest), commitSHA) {
		t.Fatalf("approved fixed source read did not use the pinned commit argument: %+v err=%v calls=%d arguments=%s",
			result, err, client.callCalls, client.lastRequest)
	}
}

type githubBaselineWorkspaceGuardTestStore struct {
	WorkspaceSyncStore
	called int
	deny   bool
}

func (s *githubBaselineWorkspaceGuardTestStore) WithProjectTaskWorkspaceAccess(ctx context.Context, current task.Task,
	write bool, operation func(context.Context) error) error {
	s.called++
	if s.deny || current.ProjectID == "" || write {
		return domain.NewError(domain.CodeForbidden, "project Workspace access denied")
	}
	return operation(ctx)
}

func TestGitHubBaselineWorkspaceReadRequiresCurrentAuthorization(t *testing.T) {
	broker := &CloudDSHToolBroker{}
	current := task.Task{ProjectID: "project-test"}
	called := 0
	read := func(context.Context) error { called++; return nil }
	if err := broker.withGitHubBaselineWorkspaceRead(context.Background(), current, &WorkspaceSyncService{}, read); domain.CodeOf(err) != domain.CodeForbidden || called != 0 {
		t.Fatalf("project Workspace read without a guard = %v, calls=%d", err, called)
	}
	guard := &githubBaselineWorkspaceGuardTestStore{deny: true}
	service := &WorkspaceSyncService{store: guard}
	if err := broker.withGitHubBaselineWorkspaceRead(context.Background(), current, service, read); domain.CodeOf(err) != domain.CodeForbidden || called != 0 {
		t.Fatalf("revoked project Workspace read = %v, calls=%d", err, called)
	}
	guard.deny = false
	if err := broker.withGitHubBaselineWorkspaceRead(context.Background(), current, service, read); err != nil || called != 1 || guard.called != 2 {
		t.Fatalf("authorized project Workspace read = %v, calls=%d guard=%d", err, called, guard.called)
	}
	if err := broker.withGitHubBaselineWorkspaceRead(context.Background(), task.Task{}, service, read); domain.CodeOf(err) != domain.CodeForbidden || called != 1 {
		t.Fatalf("personal Workspace read without an authorizer = %v, calls=%d", err, called)
	}
}

func TestGitHubIssueBaselineBindsApprovedReadsToTaskWorkspaceSnapshot(t *testing.T) {
	const (
		commitSHA = "2e9d26c8c37aae03e3f9d4e90b7116f5accb7cab"
		treeSHA   = "aa9d26c8c37aae03e3f9d4e90b7116f5accb7cab"
	)
	client := &recordingSelectedMCPClient{cloudDSHMCPClientStub: &cloudDSHMCPClientStub{tools: []MCPConnectorToolDefinition{
		{Name: "issue_read", InputSchema: json.RawMessage(`{"type":"object"}`)},
		{Name: "get_commit", InputSchema: json.RawMessage(githubModernCommitSchema)},
		{Name: "get_repository_tree", InputSchema: json.RawMessage(`{"type":"object"}`)},
		{Name: "get_file_contents", InputSchema: json.RawMessage(`{"type":"object"}`)},
	}}}
	broker, store, claimed := selectedMCPTestFixture(t, client)
	workspaceID := "w1234567"
	inputRevision, taskRevision := int64(0), int64(0)
	contextDigest := sha256.Sum256([]byte("task input workspace manifest"))
	claimed.WorkspaceID, claimed.InputRevision, claimed.WorkspaceCheckpointRevision = workspaceID, &inputRevision, &inputRevision
	claimed.ContextDigest = contextDigest[:]
	claimed.ConversationID = "c1234567"
	claimed.CurrentRevision, claimed.DesiredRevision = &taskRevision, &taskRevision
	claimed.Authorization.Version = 1
	store.details.Task = claimed
	store.binding = &workspace.Binding{OwnerID: claimed.OwnerID, Workspace: workspace.Workspace{ID: workspaceID, OwnerID: claimed.OwnerID}, BindingVersion: 1}
	connector := store.values["k1234567"]
	connector.EndpointURL, connector.GitHubRepository = githubMCPScopedEndpoint, "acme/demo"
	store.values["k1234567"] = connector
	discoverSelectedMCPForTest(t, broker, claimed, connector.ID)

	issueArgs := json.RawMessage(`{"owner":"acme","repo":"demo","method":"get","issue_number":42}`)
	issueCall := selectedMCPCallForTest(t, "baseline-issue-read", connector.ID, "issue_read", string(issueArgs))
	client.result = MCPConnectorToolResult{StructuredContent: json.RawMessage(`{"method":"get","issue":{"number":42,"html_url":"https://github.com/acme/demo/issues/42","title":"Fix example"}}`)}
	claimed = executeApprovedGitHubMCPRead(t, broker, store, claimed, issueCall)

	commitArgs := json.RawMessage(`{"owner":"acme","repo":"demo","sha":"` + commitSHA + `","detail":"none"}`)
	commitCall := selectedMCPCallForTest(t, "baseline-commit-read", connector.ID, "get_commit", string(commitArgs))
	client.result = MCPConnectorToolResult{StructuredContent: json.RawMessage(`{"sha":"` + commitSHA + `","commit":{"tree":{"sha":"` + treeSHA + `"}}}`)}
	claimed = executeApprovedGitHubMCPRead(t, broker, store, claimed, commitCall)

	treeArgs := json.RawMessage(`{"owner":"acme","repo":"demo","tree_sha":"` + treeSHA + `","recursive":true}`)
	treeCall := selectedMCPCallForTest(t, "baseline-tree-read", connector.ID, "get_repository_tree", string(treeArgs))
	client.result = MCPConnectorToolResult{StructuredContent: json.RawMessage(`{"sha":"` + treeSHA + `","tree":[],"truncated":false}`)}
	claimed = executeApprovedGitHubMCPRead(t, broker, store, claimed, treeCall)

	fileArgs := json.RawMessage(`{"owner":"acme","repo":"demo","path":"go.mod","ref":"` + commitSHA + `"}`)
	fileCall := selectedMCPCallForTest(t, "baseline-source-read", connector.ID, "get_file_contents", string(fileArgs))
	client.result = MCPConnectorToolResult{Resources: []MCPConnectorToolResource{{URI: "repo://acme/demo/sha/" + commitSHA + "/contents/go.mod", Text: "module acme/demo"}}}
	claimed = executeApprovedGitHubMCPRead(t, broker, store, claimed, fileCall)
	remoteCalls := client.callCalls

	baselineArguments, err := json.Marshal(githubIssueBaselineInput{
		Issue:       githubIssueBaselineReadRef{CallID: issueCall.CallID, Arguments: issueArgs},
		Commit:      githubIssueBaselineReadRef{CallID: commitCall.CallID, Arguments: commitArgs},
		Tree:        githubIssueBaselineReadRef{CallID: treeCall.CallID, Arguments: treeArgs},
		SourceReads: []githubIssueBaselineReadRef{{CallID: fileCall.CallID, Arguments: fileArgs}},
	})
	if err != nil {
		t.Fatal(err)
	}
	toolCallsBeforeResolve := claimed.Usage.ToolCalls
	baselineCall := selectedMCPCallForTest(t, "baseline-resolve", connector.ID, cloudDSHMCPResolveIssueBaselineToolName, string(baselineArguments))
	result, err := broker.Execute(context.Background(), claimed, baselineCall)
	if err != nil || result.Status != AgentToolSucceeded || client.callCalls != remoteCalls ||
		store.details.Task.Usage.ToolCalls != toolCallsBeforeResolve+1 {
		t.Fatalf("resolve approved GitHub baseline = %+v err=%v remote_calls=%d/%d tool_calls=%d want=%d", result, err,
			client.callCalls, remoteCalls, store.details.Task.Usage.ToolCalls, toolCallsBeforeResolve+1)
	}
	var receipt githubIssueBaselineReceipt
	if err := json.Unmarshal([]byte(result.Output), &receipt); err != nil {
		t.Fatalf("decode baseline receipt: %v; output=%q", err, result.Output)
	}
	expectedReceiptSHA256, err := githubIssueBaselineReceiptSHA256(receipt)
	if err != nil || expectedReceiptSHA256 != receipt.ReceiptSHA256 {
		t.Fatalf("baseline receipt digest = %q err=%v, want %q", receipt.ReceiptSHA256, err, expectedReceiptSHA256)
	}
	if receipt.Version != "morde.github.issue-baseline.v1" || receipt.ReceiptSHA256 == "" || receipt.TaskID != claimed.ID ||
		receipt.TaskRevision != taskRevision || receipt.TaskAuthorizationVersion != claimed.Authorization.Version ||
		receipt.ConnectorID != connector.ID || receipt.Repository != "acme/demo" ||
		receipt.Issue.Number != 42 || receipt.Issue.URL != "https://github.com/acme/demo/issues/42" ||
		receipt.Issue.Evidence.ApprovalRequestSHA256 == "" || receipt.Source.CommitEvidence.ApprovalRequestSHA256 == "" ||
		receipt.Source.CommitSHA != commitSHA || receipt.Source.RootTreeSHA != treeSHA || len(receipt.Source.Reads) != 1 ||
		receipt.Source.Reads[0].Path != "go.mod" || receipt.Source.Reads[0].Commit != commitSHA ||
		receipt.WorkspaceCopy.WorkspaceID != workspaceID || receipt.WorkspaceCopy.InputRevision != inputRevision ||
		receipt.WorkspaceCopy.CheckpointRevision != inputRevision || receipt.WorkspaceCopy.InputContextSHA256 != hex.EncodeToString(contextDigest[:]) ||
		receipt.WorkspaceCopy.MatchesSourceContent {
		t.Fatalf("baseline receipt did not bind the approved reads and input snapshot: %+v", receipt)
	}
	if store.lastBaseline == nil {
		t.Fatal("baseline evidence was not saved")
	}
	// Exercise the new method and legacy receipts using the same approved
	// operation identities. This is a storage contract test, not a tree run.
	evidence := *store.lastBaseline
	evidence.WorkspaceCopyObserved, evidence.MatchesSourceContent = true, true
	evidence.WorkspaceCopyRevision, evidence.WorkspaceCopySHA256 = inputRevision, contextDigest[:]
	receipt.WorkspaceCopy.ComparisonState, receipt.WorkspaceCopy.ComparisonReason = "observed", ""
	receipt.WorkspaceCopy.CopyRevision, receipt.WorkspaceCopy.CopyManifestSHA256 = inputRevision, hex.EncodeToString(contextDigest[:])
	receipt.WorkspaceCopy.MatchesSourceContent, receipt.WorkspaceCopy.ComparisonMethod = true, "git_tree_sha1_v1"
	seal := func(value githubIssueBaselineReceipt) TaskGitHubIssueBaselineEvidence {
		t.Helper()
		digest, digestErr := githubIssueBaselineReceiptSHA256(value)
		if digestErr != nil {
			t.Fatal(digestErr)
		}
		value.ReceiptSHA256 = digest
		encoded, encodeErr := json.Marshal(value)
		if encodeErr != nil {
			t.Fatal(encodeErr)
		}
		sealed := evidence
		sealed.Receipt = encoded
		sealed.ReceiptSHA256, digestErr = hex.DecodeString(digest)
		if digestErr != nil {
			t.Fatal(digestErr)
		}
		return sealed
	}
	treeEvidence := seal(receipt)
	if err := ValidateTaskGitHubIssueBaselineEvidence(treeEvidence); err != nil {
		t.Fatalf("tree comparison receipt was rejected: %v", err)
	}
	tamperedReceipt := receipt
	tamperedReceipt.WorkspaceCopy.ComparisonMethod = ""
	tamperedReceipt.ReceiptSHA256 = hex.EncodeToString(treeEvidence.ReceiptSHA256)
	treeEvidence.Receipt, err = json.Marshal(tamperedReceipt)
	if err != nil || ValidateTaskGitHubIssueBaselineEvidence(treeEvidence) == nil {
		t.Fatal("removing comparison method without updating its digest was accepted")
	}
	unknownReceipt := receipt
	unknownReceipt.WorkspaceCopy.ComparisonMethod = "unknown"
	if err := ValidateTaskGitHubIssueBaselineEvidence(seal(unknownReceipt)); err == nil {
		t.Fatal("unknown comparison method was accepted")
	}
	legacyReceipt := receipt
	legacyReceipt.WorkspaceCopy.ComparisonMethod = ""
	if err := ValidateTaskGitHubIssueBaselineEvidence(seal(legacyReceipt)); err != nil {
		t.Fatalf("legacy receipt without a comparison method was rejected: %v", err)
	}

	var tampered githubIssueBaselineInput
	if err := json.Unmarshal(baselineArguments, &tampered); err != nil {
		t.Fatal(err)
	}
	tampered.Issue.Arguments = json.RawMessage(`{"owner":"acme","repo":"demo","method":"get","issue_number":43}`)
	tamperedArguments, err := json.Marshal(tampered)
	if err != nil {
		t.Fatal(err)
	}
	refused, err := broker.Execute(context.Background(), claimed, selectedMCPCallForTest(t, "baseline-resolve-tampered", connector.ID,
		cloudDSHMCPResolveIssueBaselineToolName, string(tamperedArguments)))
	if err != nil || refused.Status != AgentToolFailed || client.callCalls != remoteCalls {
		t.Fatalf("tampered Issue read reference was accepted or contacted GitHub: %+v err=%v calls=%d", refused, err, client.callCalls)
	}
}

func executeApprovedGitHubMCPRead(t *testing.T, broker *CloudDSHToolBroker, store *cloudDSHMCPStoreStub,
	claimed task.Task, call ModelToolCall) task.Task {
	t.Helper()
	pending, err := broker.Execute(context.Background(), claimed, call)
	if err != nil || pending.Status != AgentToolNeedsUser {
		t.Fatalf("GitHub read bypassed exact-call approval: result=%+v err=%v", pending, err)
	}
	resumeCloudDSHMCPApproval(t, store, task.PendingDecisionApprove)
	claimed = store.details.Task
	result, err := broker.Execute(context.Background(), claimed, call)
	if err != nil || result.Status != AgentToolSucceeded {
		t.Fatalf("approved GitHub read failed: result=%+v err=%v", result, err)
	}
	return store.details.Task
}
