package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
)

const githubMCPScopedEndpoint = "https://api.githubcopilot.com/mcp/"
const githubMCPScopedTools = "get_latest_release,get_release_by_tag,list_releases,list_pull_requests,pull_request_read,issue_read,get_commit,get_repository_tree,get_file_contents"

var githubMCPRepositoryPattern = regexp.MustCompile(`^[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,37}[a-zA-Z0-9])?/[a-zA-Z0-9_.-]{1,100}$`)
var githubMCPObjectSHA1Pattern = regexp.MustCompile(`^[0-9a-f]{40}$`)

func githubMCPRepositoryScope(endpoint, input string) (string, error) {
	if input == "" {
		return "", nil
	}
	scope := strings.TrimSpace(input)
	_, repo, _ := strings.Cut(scope, "/")
	if endpoint != githubMCPScopedEndpoint || !githubMCPRepositoryPattern.MatchString(scope) || repo == "." || repo == ".." {
		return "", domain.InvalidArgument("github_repository", "use owner/repository with the official GitHub MCP endpoint")
	}
	return strings.ToLower(scope), nil
}

func isScopedGitHubMCPTool(name string) bool {
	return scopedGitHubMCPDescription(name) != ""
}

func scopedGitHubMCPDescription(name string) string {
	switch name {
	case "get_latest_release":
		return "Read the latest published GitHub Release directly. Use its returned GitHub URL as the source."
	case "get_release_by_tag":
		return "Read the published GitHub Release for an exact tag."
	case "list_releases":
		return "List published GitHub Releases and their source URLs."
	case "list_pull_requests":
		return "List pull requests and their source URLs."
	case "pull_request_read":
		return "Read one pull request with a verified PR number and use the returned GitHub URL as the source."
	case "issue_read":
		return "Read issue details only (method=get) from the authorized repository."
	case "get_commit":
		return "Read metadata for an exact 40-character commit SHA in the authorized repository; omit diffs."
	case "get_repository_tree":
		return "Read a repository tree only by its exact 40-character tree SHA in the authorized repository; set recursive=true to request its full tree."
	case "get_file_contents":
		return "Read one file or directory path from the authorized repository at an exact 40-character commit SHA; floating refs are rejected."
	default:
		return ""
	}
}

func scopedGitHubMCPInputSchema(name string, original json.RawMessage) json.RawMessage {
	switch name {
	case "issue_read":
		return json.RawMessage(`{"type":"object","properties":{"method":{"type":"string","enum":["get"]},"owner":{"type":"string","minLength":1},"repo":{"type":"string","minLength":1},"issue_number":{"type":"integer","minimum":1}},"required":["method","owner","repo","issue_number"],"additionalProperties":false}`)
	case "get_commit":
		var input struct {
			Type       string                     `json:"type"`
			Properties map[string]json.RawMessage `json:"properties"`
			Required   []string                   `json:"required"`
		}
		if json.Unmarshal(original, &input) != nil || input.Type != "object" {
			return nil
		}
		for _, name := range []string{"owner", "repo", "sha"} {
			var property struct {
				Type string `json:"type"`
			}
			if json.Unmarshal(input.Properties[name], &property) != nil || property.Type != "string" {
				return nil
			}
		}
		needsDetail, needsLegacy := false, false
		for _, required := range input.Required {
			if required != "owner" && required != "repo" && required != "sha" && required != "detail" && required != "include_diff" {
				return nil
			}
			needsDetail = needsDetail || required == "detail"
			needsLegacy = needsLegacy || required == "include_diff"
		}
		if !needsLegacy && githubSchemaSupportsValue(input.Properties["detail"], "string", json.RawMessage(`"none"`)) {
			return json.RawMessage(`{"type":"object","properties":{"owner":{"type":"string","minLength":1},"repo":{"type":"string","minLength":1},"sha":{"type":"string","pattern":"^[0-9a-f]{40}$"},"detail":{"type":"string","const":"none"}},"required":["owner","repo","sha","detail"],"additionalProperties":false}`)
		}
		if !needsDetail && githubSchemaSupportsValue(input.Properties["include_diff"], "boolean", json.RawMessage(`false`)) {
			return json.RawMessage(`{"type":"object","properties":{"owner":{"type":"string","minLength":1},"repo":{"type":"string","minLength":1},"sha":{"type":"string","pattern":"^[0-9a-f]{40}$"},"include_diff":{"type":"boolean","const":false}},"required":["owner","repo","sha","include_diff"],"additionalProperties":false}`)
		}
		return nil
	case "get_repository_tree":
		return json.RawMessage(`{"type":"object","properties":{"owner":{"type":"string","minLength":1},"repo":{"type":"string","minLength":1},"tree_sha":{"type":"string","pattern":"^[0-9a-f]{40}$"},"recursive":{"type":"boolean"}},"required":["owner","repo","tree_sha"],"additionalProperties":false}`)
	case "get_file_contents":
		return json.RawMessage(`{"type":"object","properties":{"owner":{"type":"string","minLength":1},"repo":{"type":"string","minLength":1},"path":{"type":"string","minLength":1},"ref":{"type":"string","pattern":"^[0-9a-f]{40}$"}},"required":["owner","repo","path","ref"],"additionalProperties":false}`)
	default:
		return nil
	}
}

func githubSchemaSupportsValue(raw json.RawMessage, expectedType string, expected json.RawMessage) bool {
	var property struct {
		Type  string            `json:"type"`
		Enum  []json.RawMessage `json:"enum"`
		Const json.RawMessage   `json:"const"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &property) != nil || property.Type != expectedType {
		return false
	}
	if len(property.Const) != 0 && !bytes.Equal(bytes.TrimSpace(property.Const), expected) {
		return false
	}
	if property.Enum == nil {
		return true
	}
	for _, candidate := range property.Enum {
		if bytes.Equal(bytes.TrimSpace(candidate), expected) {
			return true
		}
	}
	return false
}

func githubMCPConnectorHeaders(connector MCPConnectorRecord, headers http.Header) http.Header {
	out := githubMCPRequestHeaders(connector.EndpointURL, headers)
	if connector.GitHubRepository != "" && connector.EndpointURL == githubMCPScopedEndpoint {
		out.Del("X-Mcp-Toolsets")
		out.Set(githubMCPToolsHeader, githubMCPScopedTools)
	}
	return out
}

func filterScopedGitHubMCPTools(connector MCPConnectorRecord, tools []MCPConnectorToolDefinition) []MCPConnectorToolDefinition {
	if connector.GitHubRepository == "" {
		return filterGitHubMCPReadOnlyTools(connector.EndpointURL, tools)
	}
	filtered := make([]MCPConnectorToolDefinition, 0, len(tools))
	if _, err := githubMCPRepositoryScope(connector.EndpointURL, connector.GitHubRepository); err != nil {
		return filtered
	}
	for _, tool := range tools {
		if description := scopedGitHubMCPDescription(tool.Name); description != "" {
			tool.Description = description + " Authorized repository: " + connector.GitHubRepository + ". Only use the exact authorized owner and repository."
			if inputSchema := scopedGitHubMCPInputSchema(tool.Name, tool.InputSchema); len(inputSchema) > 0 {
				tool.InputSchema = inputSchema
			} else if tool.Name == "get_commit" {
				// Do not invent a commit argument the connector did not publish.
				continue
			}
			filtered = append(filtered, tool)
		}
	}
	return filtered
}

// Enforce the stored repository at dispatch rather than trusting the upstream
// discovery catalogue, provider headers, model-provided names or cached grants.
func authorizeGitHubMCPRepository(connector MCPConnectorRecord, tool string, arguments []byte) error {
	if connector.GitHubRepository == "" {
		if !isGitHubMCPRemoteEndpoint(connector.EndpointURL) || isGitHubMCPReadOnlyTool(tool) {
			return nil
		}
		return domain.NewError(domain.CodeForbidden, "GitHub MCP tool is outside the server-side read-only allowlist")
	}
	if !isScopedGitHubMCPTool(tool) || connector.EndpointURL != githubMCPScopedEndpoint {
		return domain.NewError(domain.CodeForbidden, "GitHub tool is outside the selected read-only allowlist")
	}
	var input map[string]json.RawMessage
	var owner, repo string
	if !validAgentJSONObject(arguments, maxAgentToolArgsBytes) || json.Unmarshal(arguments, &input) != nil ||
		json.Unmarshal(input["owner"], &owner) != nil || json.Unmarshal(input["repo"], &repo) != nil ||
		owner != strings.TrimSpace(owner) || repo != strings.TrimSpace(repo) {
		return domain.NewError(domain.CodeForbidden, "GitHub repository arguments are invalid")
	}
	for key := range input {
		if key != "owner" && strings.EqualFold(key, "owner") || key != "repo" && strings.EqualFold(key, "repo") {
			return domain.NewError(domain.CodeForbidden, "GitHub repository arguments are ambiguous")
		}
	}
	scope, err := githubMCPRepositoryScope(connector.EndpointURL, owner+"/"+repo)
	if err != nil || scope != connector.GitHubRepository {
		return domain.NewError(domain.CodeForbidden, "GitHub repository is not selected for this connector")
	}
	if err := validateScopedGitHubMCPReadArguments(tool, input); err != nil {
		return domain.NewError(domain.CodeForbidden, "GitHub read arguments are outside the selected operation")
	}
	return nil
}

func validateScopedGitHubMCPReadArguments(tool string, input map[string]json.RawMessage) error {
	stringValue := func(key string) (string, error) {
		var value string
		if err := json.Unmarshal(input[key], &value); err != nil || value == "" || value != strings.TrimSpace(value) {
			return "", domain.InvalidArgument(key, "must be a non-empty trimmed string")
		}
		return value, nil
	}
	allowedKeys := map[string]bool{"owner": true, "repo": true}
	addAllowed := func(keys ...string) {
		for _, key := range keys {
			allowedKeys[key] = true
		}
	}
	switch tool {
	case "issue_read":
		addAllowed("method", "issue_number")
		for key := range input {
			if !allowedKeys[key] {
				return domain.InvalidArgument(key, "is not allowed for issue details")
			}
		}
		method, err := stringValue("method")
		if err != nil || method != "get" {
			return domain.InvalidArgument("method", "only issue detail reads are allowed")
		}
		var number json.Number
		if err := json.Unmarshal(input["issue_number"], &number); err != nil {
			return domain.InvalidArgument("issue_number", "must be a positive integer")
		}
		parsed, err := strconv.ParseInt(number.String(), 10, 64)
		if err != nil || parsed < 1 {
			return domain.InvalidArgument("issue_number", "must be a positive integer")
		}
		return nil
	case "get_commit":
		addAllowed("sha", "include_diff", "detail")
		for key := range input {
			if !allowedKeys[key] {
				return domain.InvalidArgument(key, "is not allowed for commit metadata")
			}
		}
		sha, err := stringValue("sha")
		if err != nil || !githubMCPObjectSHA1Pattern.MatchString(sha) {
			return domain.InvalidArgument("sha", "must be a full lowercase 40-character object ID")
		}
		legacy, hasLegacy := input["include_diff"]
		detail, hasDetail := input["detail"]
		if hasLegacy == hasDetail || hasLegacy && strings.TrimSpace(string(legacy)) != "false" ||
			hasDetail && strings.TrimSpace(string(detail)) != `"none"` {
			return domain.InvalidArgument("detail", "must select exactly one supported bounded metadata mode")
		}
		return nil
	case "get_repository_tree":
		addAllowed("tree_sha", "recursive")
		for key := range input {
			if !allowedKeys[key] {
				return domain.InvalidArgument(key, "is not allowed for a tree read")
			}
		}
		treeSHA, err := stringValue("tree_sha")
		if err != nil || !githubMCPObjectSHA1Pattern.MatchString(treeSHA) {
			return domain.InvalidArgument("tree_sha", "must be a full lowercase 40-character object ID")
		}
		if recursive, present := input["recursive"]; present {
			value := strings.TrimSpace(string(recursive))
			if value != "true" && value != "false" {
				return domain.InvalidArgument("recursive", "must be a boolean")
			}
		}
		return nil
	case "get_file_contents":
		addAllowed("path", "ref")
		for key := range input {
			if !allowedKeys[key] {
				return domain.InvalidArgument(key, "is not allowed for a pinned source read")
			}
		}
		pathValue, err := stringValue("path")
		if err != nil || !safeGitHubRepositoryPath(pathValue) {
			return domain.InvalidArgument("path", "must be a normalized repository-relative path")
		}
		ref, err := stringValue("ref")
		if err != nil || !githubMCPObjectSHA1Pattern.MatchString(ref) {
			return domain.InvalidArgument("ref", "must be a full lowercase 40-character commit SHA")
		}
		return nil
	default:
		// Keep existing Release and pull request reads scoped to this repository.
		return nil
	}
}

func safeGitHubRepositoryPath(value string) bool {
	if value == "" || strings.HasPrefix(value, "/") || strings.ContainsAny(value, "\\\x00") || strings.TrimSpace(value) != value {
		return false
	}
	for _, segment := range strings.Split(value, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return false
		}
	}
	return true
}

type githubIssueBaselineReadRef struct {
	CallID    string          `json:"call_id"`
	Arguments json.RawMessage `json:"arguments"`
}

type githubIssueBaselineInput struct {
	Issue       githubIssueBaselineReadRef   `json:"issue"`
	Commit      githubIssueBaselineReadRef   `json:"commit"`
	Tree        githubIssueBaselineReadRef   `json:"tree"`
	SourceReads []githubIssueBaselineReadRef `json:"source_reads"`
}

// This local tool is separate from the connector's pinned remote schema; it
// revalidates already-approved reads and does not issue a GitHub request.
func githubIssueBaselineLocalTools(connector MCPConnectorRecord, tools []MCPConnectorToolDefinition) []MCPConnectorToolDefinition {
	repository, err := githubMCPRepositoryScope(connector.EndpointURL, connector.GitHubRepository)
	if err != nil || repository == "" || repository != connector.GitHubRepository {
		return nil
	}
	required := map[string]bool{"issue_read": false, "get_commit": false, "get_repository_tree": false, "get_file_contents": false}
	for _, tool := range tools {
		if _, exists := required[tool.Name]; exists {
			required[tool.Name] = true
		}
	}
	for _, present := range required {
		if !present {
			return nil
		}
	}
	return []MCPConnectorToolDefinition{{Name: cloudDSHMCPResolveIssueBaselineToolName,
		Description: "Morde local operation: call through mcp_call after approved Issue, fixed commit, tree and at least one source-file read. The commit result must identify its root tree; if it does not, the baseline cannot be proven. Each reference contains the prior call_id and its exact arguments. It revalidates those reads and the unchanged authorized Workspace; it does not read GitHub again or grant permission.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"issue":{"type":"object","properties":{"call_id":{"type":"string"},"arguments":{"type":"object"}},"required":["call_id","arguments"],"additionalProperties":false},"commit":{"type":"object","properties":{"call_id":{"type":"string"},"arguments":{"type":"object"}},"required":["call_id","arguments"],"additionalProperties":false},"tree":{"type":"object","properties":{"call_id":{"type":"string"},"arguments":{"type":"object"}},"required":["call_id","arguments"],"additionalProperties":false},"source_reads":{"type":"array","minItems":1,"maxItems":32,"items":{"type":"object","properties":{"call_id":{"type":"string"},"arguments":{"type":"object"}},"required":["call_id","arguments"],"additionalProperties":false}}},"required":["issue","commit","tree","source_reads"],"additionalProperties":false}`)}}
}

type githubIssueBaselineReadEvidence struct {
	OperationID           string `json:"operation_id"`
	CallID                string `json:"call_id"`
	Tool                  string `json:"tool"`
	ApprovalID            string `json:"approval_id"`
	ApprovalVersion       int64  `json:"approval_version"`
	RequestSHA256         string `json:"request_sha256"`
	ApprovalRequestSHA256 string `json:"approval_request_sha256"`
	ResultSHA256          string `json:"result_sha256"`
}

type githubIssueBaselineAuthorization struct {
	ConnectorOwnerID    string `json:"connector_owner_id"`
	ProjectID           string `json:"project_id,omitempty"`
	ProjectGrantVersion int64  `json:"project_grant_version,omitempty"`
	ConnectorRevision   int64  `json:"connector_revision"`
	CredentialVersion   int64  `json:"credential_version"`
	GrantVersion        int64  `json:"grant_version"`
	ToolSchemaSHA256    string `json:"tool_schema_sha256"`
}

type githubIssueBaselineSourceRead struct {
	Path     string                          `json:"path"`
	Commit   string                          `json:"commit_sha"`
	Evidence githubIssueBaselineReadEvidence `json:"evidence"`
}

type githubIssueBaselineRuntimeView = TaskGitHubIssueBaselineWorkspaceView

type githubIssueBaselineReceipt struct {
	Version                  string                           `json:"version"`
	ReceiptSHA256            string                           `json:"receipt_sha256"`
	TaskID                   string                           `json:"task_id"`
	TaskOwnerID              string                           `json:"task_owner_id"`
	InitiatorID              string                           `json:"initiator_id"`
	ConversationID           string                           `json:"conversation_id"`
	TaskRevision             int64                            `json:"task_revision"`
	TaskAuthorizationVersion int64                            `json:"task_authorization_version"`
	ConnectorID              string                           `json:"connector_id"`
	Repository               string                           `json:"repository"`
	Authorization            githubIssueBaselineAuthorization `json:"authorization"`
	Issue                    struct {
		Number   int64                           `json:"number"`
		URL      string                          `json:"url"`
		Evidence githubIssueBaselineReadEvidence `json:"evidence"`
	} `json:"issue"`
	Source struct {
		CommitSHA      string                          `json:"commit_sha"`
		RootTreeSHA    string                          `json:"root_tree_sha"`
		CommitEvidence githubIssueBaselineReadEvidence `json:"commit_evidence"`
		TreeEvidence   githubIssueBaselineReadEvidence `json:"tree_evidence"`
		Reads          []githubIssueBaselineSourceRead `json:"reads"`
	} `json:"source"`
	WorkspaceCopy struct {
		Kind                   string                          `json:"kind"`
		WorkspaceID            string                          `json:"workspace_id"`
		WorkspaceOwnerID       string                          `json:"workspace_owner_id"`
		ProjectResourceVersion int64                           `json:"project_resource_version"`
		BindingVersion         int64                           `json:"binding_version"`
		InputRevision          int64                           `json:"input_revision"`
		CheckpointRevision     int64                           `json:"checkpoint_revision"`
		InputContextSHA256     string                          `json:"input_context_sha256"`
		CopyRevision           int64                           `json:"copy_revision"`
		CopyManifestSHA256     string                          `json:"copy_manifest_sha256,omitempty"`
		ComparisonState        string                          `json:"comparison_state"`
		ComparisonReason       string                          `json:"comparison_reason,omitempty"`
		ComparisonMethod       string                          `json:"comparison_method,omitempty"`
		MatchesSourceContent   bool                            `json:"matches_source_content"`
		BaselineView           *githubIssueBaselineRuntimeView `json:"baseline_view,omitempty"`
	} `json:"workspace_copy"`
}

type githubIssueBaselineBuild struct {
	Receipt    githubIssueBaselineReceipt
	Operations []TaskGitHubIssueBaselineOperation
}

type githubIssueReadArguments struct {
	Owner       string `json:"owner"`
	Repo        string `json:"repo"`
	Method      string `json:"method"`
	IssueNumber int64  `json:"issue_number"`
}

type githubCommitReadArguments struct {
	Owner       string `json:"owner"`
	Repo        string `json:"repo"`
	SHA         string `json:"sha"`
	IncludeDiff bool   `json:"include_diff"`
	Detail      string `json:"detail,omitempty"`
}

type githubTreeReadArguments struct {
	Owner     string `json:"owner"`
	Repo      string `json:"repo"`
	TreeSHA   string `json:"tree_sha"`
	Recursive bool   `json:"recursive,omitempty"`
}

type githubFileReadArguments struct {
	Owner string `json:"owner"`
	Repo  string `json:"repo"`
	Path  string `json:"path"`
	Ref   string `json:"ref"`
}

// Prefer structured output when present. Older MCP protocol versions return
// GitHub metadata operations as one JSON text block instead.
func githubBaselineResultObject(result cloudDSHMCPOutput) ([]byte, bool) {
	if result.IsError || result.UnsupportedContent || len(result.Images) != 0 || len(result.Resources) != 0 {
		return nil, false
	}
	if len(result.StructuredContent) != 0 {
		return result.StructuredContent, validGitHubBaselineJSONObject(result.StructuredContent)
	}
	if len(result.Text) != 1 || !validGitHubBaselineJSONObject([]byte(result.Text[0])) {
		return nil, false
	}
	return []byte(result.Text[0]), true
}

// encoding/json matches struct fields case-insensitively. Reject aliases at
// every nesting level so an external result cannot provide conflicting
// identities that are silently selected by decoding order.
func validGitHubBaselineJSONObject(raw []byte) bool {
	if !validAgentJSONObject(raw, maxAgentToolOutputBytes) {
		return false
	}
	var value any
	if json.Unmarshal(raw, &value) != nil {
		return false
	}
	var unambiguous func(any) bool
	unambiguous = func(item any) bool {
		switch typed := item.(type) {
		case map[string]any:
			keys := make([]string, 0, len(typed))
			for key, nested := range typed {
				for _, previous := range keys {
					if strings.EqualFold(previous, key) {
						return false
					}
				}
				keys = append(keys, key)
				if !unambiguous(nested) {
					return false
				}
			}
		case []any:
			for _, nested := range typed {
				if !unambiguous(nested) {
					return false
				}
			}
		}
		return true
	}
	return unambiguous(value)
}

// Modern GitHub MCP may also include its legacy JSON text next to structured
// output. If that text is an object, validate it before comparing identities;
// ordinary human-readable status text is not an identity assertion.
func githubBaselineAlternateJSONObject(result cloudDSHMCPOutput) ([]byte, bool) {
	if len(result.StructuredContent) == 0 || len(result.Text) != 1 {
		return nil, true
	}
	text := strings.TrimSpace(result.Text[0])
	if !strings.HasPrefix(text, "{") {
		return nil, true
	}
	if !validGitHubBaselineJSONObject([]byte(text)) {
		return nil, false
	}
	return []byte(text), true
}

func githubBaselineCommitRoot(result cloudDSHMCPOutput, expectedSHA string) (string, bool) {
	type commitIdentity struct {
		SHA  string `json:"sha"`
		Tree struct {
			SHA string `json:"sha"`
		} `json:"tree"`
		Commit struct {
			Tree struct {
				SHA string `json:"sha"`
			} `json:"tree"`
		} `json:"commit"`
	}
	var response commitIdentity
	object, valid := githubBaselineResultObject(result)
	if !valid || json.Unmarshal(object, &response) != nil || response.SHA != expectedSHA ||
		response.Tree.SHA != "" && response.Commit.Tree.SHA != "" && response.Tree.SHA != response.Commit.Tree.SHA {
		return "", false
	}
	root := response.Tree.SHA
	if root == "" {
		root = response.Commit.Tree.SHA
	}
	if !validGitHubIssueBaselineSHA(root) {
		return "", false
	}
	other, valid := githubBaselineAlternateJSONObject(result)
	if !valid {
		return "", false
	}
	if len(other) != 0 {
		var alternate commitIdentity
		if json.Unmarshal(other, &alternate) != nil || alternate.SHA != "" && alternate.SHA != expectedSHA ||
			alternate.Tree.SHA != "" && alternate.Tree.SHA != root ||
			alternate.Commit.Tree.SHA != "" && alternate.Commit.Tree.SHA != root {
			return "", false
		}
	}
	return root, true
}

func (b *CloudDSHToolBroker) resolveSelectedGitHubIssueBaseline(ctx context.Context, current task.Task,
	grant TaskMCPConnectorGrant, raw json.RawMessage) (AgentToolResult, error) {
	principal := identity.Principal{Kind: identity.Kind(current.Authorization.Kind), Scopes: agentScopeSnapshot(current.Authorization.Scopes)}
	if ctx == nil || current.WorkspaceID == "" || !domain.ValidWorkspaceID(current.WorkspaceID) ||
		current.InputRevision == nil || current.WorkspaceCheckpointRevision == nil ||
		*current.InputRevision < 0 || *current.InputRevision != *current.WorkspaceCheckpointRevision || len(current.ContextDigest) != sha256.Size {
		return AgentToolResult{Status: AgentToolFailed, Output: "Issue 基线尚未绑定到未修改的 Task Workspace 输入快照。"}, nil
	}
	if !principal.HasScope(identity.ScopeMCPControl) {
		return AgentToolResult{Status: AgentToolFailed, Output: "当前 Task 授权不允许读取所选 MCP 连接器。"}, nil
	}
	if grant.TaskID != current.ID || grant.OwnerID != current.OwnerID || !domain.ValidMCPConnectorID(grant.ConnectorID) ||
		!domain.ValidUserID(grant.ConnectorOwnerID) || grant.GrantVersion < 1 || grant.ConnectorRevision < 1 || grant.CredentialVersion < 0 {
		return AgentToolResult{Status: AgentToolFailed, Output: "Issue 基线连接器授权不再匹配当前 Task。"}, nil
	}
	connectors, connectorsOK := b.store.(MCPConnectorStore)
	operations, operationsOK := b.store.(MCPConnectorOperationStore)
	if !connectorsOK || !operationsOK {
		return AgentToolResult{Status: AgentToolFailed, Output: "Issue 基线回执存储暂不可用。"}, nil
	}
	if err := authorizeTaskMCPProjectConnector(ctx, b.store, current, grant); err != nil {
		return selectedMCPFailure(ctx, err)
	}
	connector, err := connectors.GetMCPConnector(ctx, grant.ConnectorOwnerID, grant.ConnectorID)
	if err != nil || connector.ID != grant.ConnectorID || connector.OwnerID != grant.ConnectorOwnerID || !connector.Enabled ||
		connector.Revision != grant.ConnectorRevision || connector.CredentialVersion != grant.CredentialVersion ||
		connector.EndpointURL != githubMCPScopedEndpoint || connector.GitHubRepository == "" {
		return AgentToolResult{Status: AgentToolFailed, Output: "Issue 基线需要当前已授权的仓库限定 GitHub 连接器。"}, nil
	}
	repository, err := githubMCPRepositoryScope(connector.EndpointURL, connector.GitHubRepository)
	if err != nil || repository != connector.GitHubRepository ||
		validateTaskMCPConnectorToolSchema(grant.ToolSchema, grant.ToolSchemaSHA256) != nil {
		return AgentToolResult{Status: AgentToolFailed, Output: "Issue 基线连接器范围或已发现工具目录无效。"}, nil
	}
	for _, toolName := range []string{"issue_read", "get_commit", "get_repository_tree", "get_file_contents"} {
		if _, err := definitionForPinnedMCPTool(grant.ToolSchema, grant.ConnectorID,
			cloudDSHMCPToolName(grant.ConnectorID, toolName), toolName); err != nil {
			return AgentToolResult{Status: AgentToolFailed, Output: "Issue 基线所需的 GitHub 只读能力尚未实际发现。"}, nil
		}
	}
	if currentMCPTaskRevisionValue, err := currentMCPTaskRevision(current); err != nil || currentMCPTaskRevisionValue == nil {
		return AgentToolResult{Status: AgentToolFailed, Output: "Issue 基线 Task 修订不可用或正在变化。"}, nil
	} else {
		workspaceSync := workspaceServiceForBaseline(b)
		if workspaceSync != nil && (workspaceSync.store == nil || workspaceSync.currentDirectory == nil ||
			workspaceSync.currentRevision == nil || workspaceSync.verifyCurrent == nil) {
			workspaceSync = nil // An incomplete service cannot perform a Workspace comparison.
		}
		var build githubIssueBaselineBuild
		err := b.withGitHubBaselineWorkspaceRead(ctx, current, workspaceSync, func(readCtx context.Context) error {
			var buildErr error
			build, buildErr = buildGitHubIssueBaselineReceipt(readCtx, operations, connector, grant, current, *currentMCPTaskRevisionValue,
				repository, raw, workspaceSync)
			return buildErr
		})
		if err != nil {
			if ctx.Err() != nil {
				return AgentToolResult{}, ctx.Err()
			}
			return AgentToolResult{Status: AgentToolFailed, Output: "无法从同一 Task、同一仓库的已批准读取回执中建立 Issue 基线。"}, nil
		}
		if build.Receipt.WorkspaceCopy.MatchesSourceContent && b.runtime != nil {
			pairingReceiptSHA256, digestErr := githubIssueBaselineReceiptSHA256(build.Receipt)
			if digestErr == nil && validSyncDigest(pairingReceiptSHA256) {
				pinned, pinErr := b.runtime.PinTaskWorkspaceBaselineView(ctx, current,
					build.Receipt.WorkspaceCopy.CopyManifestSHA256, pairingReceiptSHA256)
				if pinErr == nil {
					build.Receipt.WorkspaceCopy.BaselineView = &githubIssueBaselineRuntimeView{
						PairingReceiptSHA256: pairingReceiptSHA256, SourceViewID: pinned.SourceViewID,
						SourceSnapshotSHA256: pinned.SourceSnapshotSHA256, ViewID: pinned.BaselineViewID,
						SnapshotSHA256: pinned.BaselineSnapshotSHA256, ReadOnly: pinned.ReadOnly,
					}
				} else if ctx.Err() != nil {
					return AgentToolResult{}, ctx.Err()
				}
			}
		}
		build.Receipt.ReceiptSHA256 = ""
		finalReceiptSHA256, digestErr := githubIssueBaselineReceiptSHA256(build.Receipt)
		if digestErr != nil {
			return AgentToolResult{Status: AgentToolFailed, Output: "Issue 基线回执摘要无法确认。"}, nil
		}
		build.Receipt.ReceiptSHA256 = finalReceiptSHA256
		encoded, err := json.Marshal(build.Receipt)
		if err != nil || len(encoded) > maxAgentToolOutputBytes {
			return AgentToolResult{Status: AgentToolFailed, Output: "Issue 基线回执超过当前任务的输出上限。"}, nil
		}
		baselineStore, ok := b.store.(TaskGitHubIssueBaselineStore)
		if !ok {
			return AgentToolResult{Status: AgentToolFailed, Output: "Issue 基线回执存储暂不可用。"}, nil
		}
		workspaceCopySHA, _ := hex.DecodeString(build.Receipt.WorkspaceCopy.CopyManifestSHA256)
		receiptSHA, decodeErr := hex.DecodeString(build.Receipt.ReceiptSHA256)
		if decodeErr != nil || len(receiptSHA) != sha256.Size || len(build.Operations) != len(build.Receipt.Source.Reads)+3 {
			return AgentToolResult{Status: AgentToolFailed, Output: "Issue 基线回执身份不完整，无法持久保存。"}, nil
		}
		inputSHA, _ := hex.DecodeString(build.Receipt.WorkspaceCopy.InputContextSHA256)
		copyRevision := build.Receipt.WorkspaceCopy.CopyRevision
		if build.Receipt.WorkspaceCopy.ComparisonState != "observed" && build.Receipt.WorkspaceCopy.ComparisonState != "pending" {
			return AgentToolResult{Status: AgentToolFailed, Output: "Issue 基线 Workspace 比较状态无效。"}, nil
		}
		evidence := TaskGitHubIssueBaselineEvidence{
			TaskID: current.ID, OwnerID: current.OwnerID, InitiatorID: current.InitiatorID, ConversationID: current.ConversationID,
			TaskRevision: *currentMCPTaskRevisionValue, TaskAuthorizationVersion: current.Authorization.Version,
			ConnectorOwnerID: grant.ConnectorOwnerID, ProjectID: grant.ProjectID,
			ProjectGrantVersion: grant.ProjectGrantVersion, ConnectorID: grant.ConnectorID, ConnectorRevision: grant.ConnectorRevision,
			CredentialVersion: grant.CredentialVersion, GrantVersion: grant.GrantVersion, ToolSchemaSHA256: append([]byte(nil), grant.ToolSchemaSHA256...),
			Repository: build.Receipt.Repository, IssueNumber: build.Receipt.Issue.Number, IssueURL: build.Receipt.Issue.URL,
			CommitSHA: build.Receipt.Source.CommitSHA, RootTreeSHA: build.Receipt.Source.RootTreeSHA,
			WorkspaceID: current.WorkspaceID, WorkspaceOwnerID: taskWorkspaceOwner(current),
			WorkspaceProjectResourceVersion: taskWorkspaceResourceVersion(current),
			BindingVersion:                  build.Receipt.WorkspaceCopy.BindingVersion,
			InputRevision:                   build.Receipt.WorkspaceCopy.InputRevision, CheckpointRevision: build.Receipt.WorkspaceCopy.CheckpointRevision,
			WorkspaceInputSHA256: inputSHA, WorkspaceCopySHA256: workspaceCopySHA, WorkspaceCopyRevision: copyRevision,
			WorkspaceCopyObserved: build.Receipt.WorkspaceCopy.ComparisonState == "observed",
			MatchesSourceContent:  build.Receipt.WorkspaceCopy.MatchesSourceContent,
			BaselineView:          build.Receipt.WorkspaceCopy.BaselineView,
			Receipt:               encoded, ReceiptSHA256: receiptSHA,
			Operations: build.Operations,
		}
		stored, _, err := baselineStore.RecordTaskGitHubIssueBaseline(ctx, evidence)
		if err != nil || !stored.Current || stored.Evidence.MatchesSourceContent != evidence.MatchesSourceContent ||
			!bytes.Equal(stored.Evidence.ReceiptSHA256, evidence.ReceiptSHA256) {
			return AgentToolResult{Status: AgentToolFailed, Output: "Issue 基线身份或授权在保存时已变化，不能保留该回执。"}, nil
		}
		return AgentToolResult{Status: AgentToolSucceeded, Output: string(encoded)}, nil
	}
}

// Hold the existing project Workspace read guard during the comparison only.
// Pinning and recording the resulting receipt perform their own revalidation
// after this guard exits, avoiding nested Store transaction lock inversion.
func (b *CloudDSHToolBroker) withGitHubBaselineWorkspaceRead(ctx context.Context, current task.Task,
	workspaceSync *WorkspaceSyncService, read func(context.Context) error) error {
	if workspaceSync == nil {
		return read(ctx) // No Workspace comparison can run without this service.
	}
	if current.ProjectID != "" {
		guard, ok := workspaceSync.store.(projectTaskWorkspaceGuard)
		if !ok {
			return domain.NewError(domain.CodeForbidden, "project Workspace authorization is unavailable")
		}
		return guard.WithProjectTaskWorkspaceAccess(ctx, current, false, read)
	}
	if b == nil || b.runtime == nil {
		return domain.NewError(domain.CodeForbidden, "Task Workspace authorization is unavailable")
	}
	if err := b.authorizeServerTaskScope(ctx, current, identity.ScopeTaskRead); err != nil {
		return err
	}
	return read(ctx)
}

func buildGitHubIssueBaselineReceipt(ctx context.Context, operations MCPConnectorOperationStore, connector MCPConnectorRecord,
	grant TaskMCPConnectorGrant, current task.Task, taskRevision int64, repository string, raw json.RawMessage,
	workspaceSync *WorkspaceSyncService) (githubIssueBaselineBuild, error) {
	arguments, err := validateAgentToolArguments(string(raw))
	if err != nil {
		return githubIssueBaselineBuild{}, err
	}
	decoder := json.NewDecoder(strings.NewReader(string(arguments)))
	decoder.DisallowUnknownFields()
	var input githubIssueBaselineInput
	if err := decoder.Decode(&input); err != nil || len(input.SourceReads) == 0 || len(input.SourceReads) > 32 {
		return githubIssueBaselineBuild{}, domain.InvalidArgument("issue_baseline", "baseline read references are invalid")
	}
	seenCallIDs := make(map[string]struct{}, 3+len(input.SourceReads))
	baselineOperations := make([]TaskGitHubIssueBaselineOperation, 0, 3+len(input.SourceReads))
	var operationBindingVersion int64 = -1
	read := func(ref githubIssueBaselineReadRef, toolName, readKind, pathValue string) (MCPConnectorOperation, cloudDSHMCPOutput, githubIssueBaselineReadEvidence, error) {
		if ref.CallID == "" || len(ref.CallID) > 256 || !utf8.ValidString(ref.CallID) || strings.ContainsRune(ref.CallID, '\x00') {
			return MCPConnectorOperation{}, cloudDSHMCPOutput{}, githubIssueBaselineReadEvidence{}, domain.InvalidArgument("call_id", "is invalid")
		}
		if _, exists := seenCallIDs[ref.CallID]; exists {
			return MCPConnectorOperation{}, cloudDSHMCPOutput{}, githubIssueBaselineReadEvidence{}, domain.InvalidArgument("call_id", "must be unique within a baseline")
		}
		seenCallIDs[ref.CallID] = struct{}{}
		args, err := validateAgentToolArguments(string(ref.Arguments))
		if err != nil || authorizeGitHubMCPRepository(connector, toolName, args) != nil {
			return MCPConnectorOperation{}, cloudDSHMCPOutput{}, githubIssueBaselineReadEvidence{}, domain.InvalidArgument("arguments", "do not match the selected repository")
		}
		scope, err := githubMCPRepositoryArgumentsScope(connector, args)
		if err != nil || scope != repository {
			return MCPConnectorOperation{}, cloudDSHMCPOutput{}, githubIssueBaselineReadEvidence{}, domain.NewError(domain.CodeForbidden, "GitHub baseline read is outside the selected repository")
		}
		alias := cloudDSHMCPToolName(grant.ConnectorID, toolName)
		requestHash, err := agentOperationHash(alias, args)
		if err != nil {
			return MCPConnectorOperation{}, cloudDSHMCPOutput{}, githubIssueBaselineReadEvidence{}, err
		}
		key := agentOperationKey(ref.CallID)
		operation, err := operations.GetMCPConnectorOperation(ctx, current.OwnerID, current.ID, grant.ConnectorID, key)
		if err != nil {
			return MCPConnectorOperation{}, cloudDSHMCPOutput{}, githubIssueBaselineReadEvidence{}, err
		}
		if operation.ID == "" || operation.TaskID != current.ID || operation.OwnerID != current.OwnerID ||
			operation.ConnectorID != grant.ConnectorID || operation.Key != key || operation.CallID != ref.CallID || operation.ToolName != alias ||
			operation.Status != task.OperationSucceeded || operation.CancelRequested || !bytes.Equal(operation.RequestHash, requestHash[:]) ||
			!sameMCPTaskRevision(operation.TaskRevision, &taskRevision) || !sameMCPConnectorOperationTaskSnapshot(operation, current) ||
			operation.ConnectorRevision != grant.ConnectorRevision || operation.CredentialVersion != grant.CredentialVersion ||
			operation.GrantVersion != grant.GrantVersion || operation.ApprovalID == "" || operation.ApprovalVersion < 1 ||
			len(operation.ApprovalRequestHash) != sha256.Size || len(operation.Result) == 0 {
			return MCPConnectorOperation{}, cloudDSHMCPOutput{}, githubIssueBaselineReadEvidence{}, domain.NewError(domain.CodeConflict, "GitHub baseline operation is not an exact approved result for this Task snapshot")
		}
		if operationBindingVersion < 0 {
			operationBindingVersion = operation.BindingVersion
		} else if operation.BindingVersion != operationBindingVersion {
			return MCPConnectorOperation{}, cloudDSHMCPOutput{}, githubIssueBaselineReadEvidence{}, domain.NewError(domain.CodeConflict, "GitHub baseline reads use different Workspace bindings")
		}
		expectedApprovalHash, err := cloudDSHMCPApprovalHash(current, taskRevision,
			ModelToolCall{CallID: ref.CallID, Name: alias}, args, cloudDSHMCPExecutionSource{
				connectorOwnerID: grant.ConnectorOwnerID, connectorID: grant.ConnectorID,
				connectorRevision: grant.ConnectorRevision, credentialVersion: grant.CredentialVersion,
				grantVersion: grant.GrantVersion, projectID: grant.ProjectID, projectGrantVersion: grant.ProjectGrantVersion,
				remoteTool: toolName, githubRepository: connector.GitHubRepository,
			})
		if err != nil || !bytes.Equal(operation.ApprovalRequestHash, expectedApprovalHash) {
			return MCPConnectorOperation{}, cloudDSHMCPOutput{}, githubIssueBaselineReadEvidence{}, domain.NewError(domain.CodeConflict, "GitHub baseline approval does not match the exact source read")
		}
		result, err := cloudDSHMCPResult(operation.Status, operation.Result)
		if err != nil || result.Status != AgentToolSucceeded {
			return MCPConnectorOperation{}, cloudDSHMCPOutput{}, githubIssueBaselineReadEvidence{}, domain.NewError(domain.CodeConflict, "GitHub baseline operation result is not a successful source read")
		}
		var stored cloudDSHMCPOutput
		if err := json.Unmarshal([]byte(operation.Result), &stored); err != nil || stored.IsError || stored.UnsupportedContent {
			return MCPConnectorOperation{}, cloudDSHMCPOutput{}, githubIssueBaselineReadEvidence{}, domain.NewError(domain.CodeConflict, "GitHub baseline operation result is invalid")
		}
		resultDigest := sha256.Sum256([]byte(operation.Result))
		evidence := githubIssueBaselineReadEvidence{OperationID: operation.ID, CallID: operation.CallID, Tool: toolName,
			ApprovalID: operation.ApprovalID, ApprovalVersion: operation.ApprovalVersion, RequestSHA256: hex.EncodeToString(operation.RequestHash),
			ApprovalRequestSHA256: hex.EncodeToString(operation.ApprovalRequestHash),
			ResultSHA256:          hex.EncodeToString(resultDigest[:])}
		baselineOperations = append(baselineOperations, TaskGitHubIssueBaselineOperation{Kind: readKind, Path: pathValue,
			OperationID: operation.ID, CallID: operation.CallID, ToolName: operation.ToolName,
			RequestSHA256: append([]byte(nil), operation.RequestHash...), ApprovalID: operation.ApprovalID,
			ApprovalVersion: operation.ApprovalVersion, ApprovalRequestSHA256: append([]byte(nil), operation.ApprovalRequestHash...),
			ResultSHA256: resultDigest[:], Result: []byte(operation.Result)})
		return operation, stored, evidence, nil
	}
	issueOperation, issueResult, issueEvidence, err := read(input.Issue, "issue_read", TaskGitHubIssueBaselineReadIssue, "")
	if err != nil {
		return githubIssueBaselineBuild{}, err
	}
	_ = issueOperation
	issueArgs, err := decodeGitHubIssueReadArguments(input.Issue.Arguments)
	if err != nil || issueArgs.Method != "get" || issueArgs.IssueNumber < 1 {
		return githubIssueBaselineBuild{}, domain.InvalidArgument("issue", "must identify an exact Issue detail read")
	}
	if err := requireGitHubBaselineRepository(repository, issueArgs.Owner, issueArgs.Repo); err != nil {
		return githubIssueBaselineBuild{}, err
	}
	type issueIdentity struct {
		Number  int64  `json:"number"`
		HTMLURL string `json:"html_url"`
	}
	type issueResponsePayload struct {
		Number  int64          `json:"number"`
		HTMLURL string         `json:"html_url"`
		Method  string         `json:"method"`
		Issue   *issueIdentity `json:"issue"`
	}
	var issueResponse issueResponsePayload
	issueObject, issueValid := githubBaselineResultObject(issueResult)
	if !issueValid || json.Unmarshal(issueObject, &issueResponse) != nil ||
		issueResponse.Issue != nil && (issueResponse.Method != "get" || issueResponse.Number != 0 || issueResponse.HTMLURL != "") ||
		issueResponse.Issue == nil && issueResponse.Method != "" {
		return githubIssueBaselineBuild{}, domain.NewError(domain.CodeConflict, "GitHub Issue response does not match the approved repository and number")
	}
	issue := issueIdentity{Number: issueResponse.Number, HTMLURL: issueResponse.HTMLURL}
	if issueResponse.Issue != nil {
		issue = *issueResponse.Issue
	}
	if issue.Number != issueArgs.IssueNumber || !githubIssueURLMatches(issue.HTMLURL, repository, issueArgs.IssueNumber) {
		return githubIssueBaselineBuild{}, domain.NewError(domain.CodeConflict, "GitHub Issue response does not match the approved repository and number")
	}
	issueOther, valid := githubBaselineAlternateJSONObject(issueResult)
	if !valid {
		return githubIssueBaselineBuild{}, domain.NewError(domain.CodeConflict, "GitHub Issue result contains ambiguous identity")
	}
	if len(issueOther) != 0 {
		var alternate issueResponsePayload
		if json.Unmarshal(issueOther, &alternate) != nil || alternate.Method != "" && alternate.Method != "get" ||
			alternate.Number != 0 && alternate.Number != issue.Number || alternate.HTMLURL != "" && alternate.HTMLURL != issue.HTMLURL ||
			alternate.Issue != nil && (alternate.Issue.Number != 0 && alternate.Issue.Number != issue.Number ||
				alternate.Issue.HTMLURL != "" && alternate.Issue.HTMLURL != issue.HTMLURL) {
			return githubIssueBaselineBuild{}, domain.NewError(domain.CodeConflict, "GitHub Issue result contains conflicting identities")
		}
	}
	commitOperation, commitResult, commitEvidence, err := read(input.Commit, "get_commit", TaskGitHubIssueBaselineReadCommit, "")
	if err != nil {
		return githubIssueBaselineBuild{}, err
	}
	_ = commitOperation
	commitArgs, err := decodeGitHubCommitReadArguments(input.Commit.Arguments)
	if err != nil || !githubMCPObjectSHA1Pattern.MatchString(commitArgs.SHA) || commitArgs.IncludeDiff ||
		commitArgs.Detail != "" && commitArgs.Detail != "none" {
		return githubIssueBaselineBuild{}, domain.InvalidArgument("commit", "must identify an exact full-SHA metadata read without a diff")
	}
	if err := requireGitHubBaselineRepository(repository, commitArgs.Owner, commitArgs.Repo); err != nil {
		return githubIssueBaselineBuild{}, err
	}
	rootTreeSHA, commitValid := githubBaselineCommitRoot(commitResult, commitArgs.SHA)
	if !commitValid {
		return githubIssueBaselineBuild{}, domain.NewError(domain.CodeConflict, "GitHub commit response does not prove one exact root tree SHA")
	}
	treeOperation, treeResult, treeEvidence, err := read(input.Tree, "get_repository_tree", TaskGitHubIssueBaselineReadTree, "")
	if err != nil {
		return githubIssueBaselineBuild{}, err
	}
	_ = treeOperation
	treeArgs, err := decodeGitHubTreeReadArguments(input.Tree.Arguments)
	if err != nil || treeArgs.TreeSHA != rootTreeSHA {
		return githubIssueBaselineBuild{}, domain.NewError(domain.CodeConflict, "GitHub tree request is not pinned to the commit root tree")
	}
	if err := requireGitHubBaselineRepository(repository, treeArgs.Owner, treeArgs.Repo); err != nil {
		return githubIssueBaselineBuild{}, err
	}
	var treeResponse struct {
		SHA     string `json:"sha"`
		TreeSHA string `json:"tree_sha"`
	}
	treeObject, treeValid := githubBaselineResultObject(treeResult)
	if !treeValid || json.Unmarshal(treeObject, &treeResponse) != nil {
		return githubIssueBaselineBuild{}, domain.NewError(domain.CodeConflict, "GitHub tree result has no verifiable identity")
	}
	observedTreeSHA := treeResponse.SHA
	if observedTreeSHA == "" {
		observedTreeSHA = treeResponse.TreeSHA
	}
	if observedTreeSHA != rootTreeSHA || treeResponse.SHA != "" && treeResponse.TreeSHA != "" && treeResponse.SHA != treeResponse.TreeSHA {
		return githubIssueBaselineBuild{}, domain.NewError(domain.CodeConflict, "GitHub tree response does not match the commit root tree")
	}
	treeOther, valid := githubBaselineAlternateJSONObject(treeResult)
	if !valid {
		return githubIssueBaselineBuild{}, domain.NewError(domain.CodeConflict, "GitHub tree result contains ambiguous identity")
	}
	if len(treeOther) != 0 {
		var alternate struct {
			SHA     string `json:"sha"`
			TreeSHA string `json:"tree_sha"`
		}
		if json.Unmarshal(treeOther, &alternate) != nil || alternate.SHA != "" && alternate.SHA != rootTreeSHA ||
			alternate.TreeSHA != "" && alternate.TreeSHA != rootTreeSHA {
			return githubIssueBaselineBuild{}, domain.NewError(domain.CodeConflict, "GitHub tree result contains conflicting identities")
		}
	}
	reads := make([]githubIssueBaselineSourceRead, 0, len(input.SourceReads))
	observedReads := make([]githubIssueBaselineObservedSource, 0, len(input.SourceReads))
	seenPaths := make(map[string]struct{}, len(input.SourceReads))
	for _, ref := range input.SourceReads {
		fileArgs, err := decodeGitHubFileReadArguments(ref.Arguments)
		if err != nil || !safeGitHubRepositoryPath(fileArgs.Path) {
			return githubIssueBaselineBuild{}, domain.InvalidArgument("source_reads", "source file paths must be unique normalized repository paths")
		}
		if _, exists := seenPaths[fileArgs.Path]; exists {
			return githubIssueBaselineBuild{}, domain.InvalidArgument("source_reads", "source file paths must be unique normalized repository paths")
		}
		seenPaths[fileArgs.Path] = struct{}{}
		operation, result, evidence, err := read(ref, "get_file_contents", TaskGitHubIssueBaselineReadSource, fileArgs.Path)
		if err != nil {
			return githubIssueBaselineBuild{}, err
		}
		_ = operation
		if err != nil || fileArgs.Ref != commitArgs.SHA || !safeGitHubRepositoryPath(fileArgs.Path) ||
			len(result.StructuredContent) == 0 && len(result.Text) == 0 && len(result.Resources) == 0 {
			return githubIssueBaselineBuild{}, domain.NewError(domain.CodeConflict, "GitHub source read is not an observed file result at the pinned commit")
		}
		if err := requireGitHubBaselineRepository(repository, fileArgs.Owner, fileArgs.Repo); err != nil {
			return githubIssueBaselineBuild{}, err
		}
		reads = append(reads, githubIssueBaselineSourceRead{Path: fileArgs.Path, Commit: commitArgs.SHA, Evidence: evidence})
		observedReads = append(observedReads, githubIssueBaselineObservedSource{Path: fileArgs.Path, Repository: repository,
			Operation: baselineOperations[len(baselineOperations)-1], Result: result})
	}
	inputRevision := *current.InputRevision
	checkpointRevision := *current.WorkspaceCheckpointRevision
	inputContextDigest := hex.EncodeToString(current.ContextDigest)
	receipt := githubIssueBaselineReceipt{Version: "morde.github.issue-baseline.v1", TaskID: current.ID,
		TaskOwnerID: current.OwnerID, InitiatorID: current.InitiatorID, ConversationID: current.ConversationID,
		TaskRevision: taskRevision, TaskAuthorizationVersion: current.Authorization.Version,
		ConnectorID: grant.ConnectorID, Repository: repository}
	receipt.Authorization = githubIssueBaselineAuthorization{ConnectorOwnerID: grant.ConnectorOwnerID, ProjectID: grant.ProjectID,
		ProjectGrantVersion: grant.ProjectGrantVersion, ConnectorRevision: grant.ConnectorRevision,
		CredentialVersion: grant.CredentialVersion, GrantVersion: grant.GrantVersion, ToolSchemaSHA256: hex.EncodeToString(grant.ToolSchemaSHA256)}
	receipt.Issue.Number, receipt.Issue.URL, receipt.Issue.Evidence = issue.Number, issue.HTMLURL, issueEvidence
	receipt.Source.CommitSHA, receipt.Source.RootTreeSHA = commitArgs.SHA, rootTreeSHA
	receipt.Source.CommitEvidence, receipt.Source.TreeEvidence, receipt.Source.Reads = commitEvidence, treeEvidence, reads
	comparison := compareGitHubIssueBaselineWorkspace(ctx, workspaceSync, current, commitArgs.SHA, rootTreeSHA, treeResult, observedReads)
	receipt.WorkspaceCopy.Kind, receipt.WorkspaceCopy.WorkspaceID = "task_workspace_input_snapshot", current.WorkspaceID
	receipt.WorkspaceCopy.WorkspaceOwnerID = taskWorkspaceOwner(current)
	receipt.WorkspaceCopy.ProjectResourceVersion = taskWorkspaceResourceVersion(current)
	receipt.WorkspaceCopy.BindingVersion = operationBindingVersion
	receipt.WorkspaceCopy.InputRevision, receipt.WorkspaceCopy.CheckpointRevision = inputRevision, checkpointRevision
	receipt.WorkspaceCopy.InputContextSHA256, receipt.WorkspaceCopy.MatchesSourceContent = inputContextDigest, false
	receipt.WorkspaceCopy.CopyRevision = comparison.Revision
	if comparison.Observed {
		receipt.WorkspaceCopy.ComparisonState = "observed"
		receipt.WorkspaceCopy.CopyManifestSHA256 = hex.EncodeToString(comparison.ManifestSHA)
	} else {
		receipt.WorkspaceCopy.ComparisonState = "pending"
	}
	receipt.WorkspaceCopy.ComparisonReason = comparison.Reason
	receipt.WorkspaceCopy.ComparisonMethod = comparison.Method
	receipt.WorkspaceCopy.MatchesSourceContent = comparison.Matches
	receiptDigest, err := githubIssueBaselineReceiptSHA256(receipt)
	if err != nil {
		return githubIssueBaselineBuild{}, err
	}
	receipt.ReceiptSHA256 = receiptDigest
	return githubIssueBaselineBuild{Receipt: receipt, Operations: baselineOperations}, nil
}

func workspaceServiceForBaseline(broker *CloudDSHToolBroker) *WorkspaceSyncService {
	if broker == nil || broker.workspaceTools == nil {
		return nil
	}
	return broker.workspaceTools.workspaces
}

func githubIssueBaselineReceiptSHA256(value githubIssueBaselineReceipt) (string, error) {
	value.ReceiptSHA256 = ""
	encoded, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:]), nil
}

func githubMCPRepositoryArgumentsScope(connector MCPConnectorRecord, arguments []byte) (string, error) {
	var input struct {
		Owner string `json:"owner"`
		Repo  string `json:"repo"`
	}
	if err := json.Unmarshal(arguments, &input); err != nil || input.Owner == "" || input.Repo == "" {
		return "", domain.InvalidArgument("repository", "owner and repository are required")
	}
	return githubMCPRepositoryScope(connector.EndpointURL, input.Owner+"/"+input.Repo)
}

func requireGitHubBaselineRepository(expected, owner, repo string) error {
	if strings.TrimSpace(owner) != owner || strings.TrimSpace(repo) != repo ||
		!githubMCPRepositoryPattern.MatchString(owner+"/"+repo) || !strings.EqualFold(owner+"/"+repo, expected) {
		return domain.NewError(domain.CodeForbidden, "GitHub baseline operation is outside the selected repository")
	}
	return nil
}

func decodeGitHubIssueReadArguments(raw json.RawMessage) (githubIssueReadArguments, error) {
	var value githubIssueReadArguments
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&value); err != nil {
		return githubIssueReadArguments{}, err
	}
	return value, nil
}

func decodeGitHubCommitReadArguments(raw json.RawMessage) (githubCommitReadArguments, error) {
	var value githubCommitReadArguments
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&value); err != nil {
		return githubCommitReadArguments{}, err
	}
	return value, nil
}

func decodeGitHubTreeReadArguments(raw json.RawMessage) (githubTreeReadArguments, error) {
	var value githubTreeReadArguments
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&value); err != nil {
		return githubTreeReadArguments{}, err
	}
	return value, nil
}

func decodeGitHubFileReadArguments(raw json.RawMessage) (githubFileReadArguments, error) {
	var value githubFileReadArguments
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&value); err != nil {
		return githubFileReadArguments{}, err
	}
	return value, nil
}

func githubIssueURLMatches(value, repository string, number int64) bool {
	parsed, err := url.Parse(value)
	if err != nil || parsed == nil || !strings.EqualFold(parsed.Scheme, "https") ||
		!strings.EqualFold(parsed.Host, "github.com") || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return false
	}
	expected := fmt.Sprintf("/%s/issues/%d", repository, number)
	return strings.EqualFold(parsed.EscapedPath(), expected)
}
