package app

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"morde/server/internal/domain"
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
		return "Read a repository tree only by its exact 40-character tree SHA in the authorized repository."
	case "get_file_contents":
		return "Read one file or directory path from the authorized repository at an exact 40-character commit SHA; floating refs are rejected."
	default:
		return ""
	}
}

func scopedGitHubMCPInputSchema(name string) json.RawMessage {
	switch name {
	case "issue_read":
		return json.RawMessage(`{"type":"object","properties":{"method":{"type":"string","enum":["get"]},"owner":{"type":"string","minLength":1},"repo":{"type":"string","minLength":1},"issue_number":{"type":"integer","minimum":1}},"required":["method","owner","repo","issue_number"],"additionalProperties":false}`)
	case "get_commit":
		return json.RawMessage(`{"type":"object","properties":{"owner":{"type":"string","minLength":1},"repo":{"type":"string","minLength":1},"sha":{"type":"string","pattern":"^[0-9a-f]{40}$"},"include_diff":{"type":"boolean","const":false}},"required":["owner","repo","sha","include_diff"],"additionalProperties":false}`)
	case "get_repository_tree":
		return json.RawMessage(`{"type":"object","properties":{"owner":{"type":"string","minLength":1},"repo":{"type":"string","minLength":1},"tree_sha":{"type":"string","pattern":"^[0-9a-f]{40}$"}},"required":["owner","repo","tree_sha"],"additionalProperties":false}`)
	case "get_file_contents":
		return json.RawMessage(`{"type":"object","properties":{"owner":{"type":"string","minLength":1},"repo":{"type":"string","minLength":1},"path":{"type":"string","minLength":1},"ref":{"type":"string","pattern":"^[0-9a-f]{40}$"}},"required":["owner","repo","path","ref"],"additionalProperties":false}`)
	default:
		return nil
	}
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
			if inputSchema := scopedGitHubMCPInputSchema(tool.Name); len(inputSchema) > 0 {
				tool.InputSchema = inputSchema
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
		addAllowed("sha", "include_diff")
		for key := range input {
			if !allowedKeys[key] {
				return domain.InvalidArgument(key, "is not allowed for commit metadata")
			}
		}
		sha, err := stringValue("sha")
		if err != nil || !githubMCPObjectSHA1Pattern.MatchString(sha) {
			return domain.InvalidArgument("sha", "must be a full lowercase 40-character object ID")
		}
		var includeDiff bool
		if err := json.Unmarshal(input["include_diff"], &includeDiff); err != nil || includeDiff {
			return domain.InvalidArgument("include_diff", "must be false for bounded metadata reads")
		}
		return nil
	case "get_repository_tree":
		addAllowed("tree_sha")
		for key := range input {
			if !allowedKeys[key] {
				return domain.InvalidArgument(key, "is not allowed for a tree read")
			}
		}
		treeSHA, err := stringValue("tree_sha")
		if err != nil || !githubMCPObjectSHA1Pattern.MatchString(treeSHA) {
			return domain.InvalidArgument("tree_sha", "must be a full lowercase 40-character object ID")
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
