package app

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strings"

	"morde/server/internal/domain"
)

const githubMCPScopedEndpoint = "https://api.githubcopilot.com/mcp/"
const githubMCPScopedTools = "get_latest_release,get_release_by_tag,list_releases,list_pull_requests,pull_request_read"

var githubMCPRepositoryPattern = regexp.MustCompile(`^[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,37}[a-zA-Z0-9])?/[a-zA-Z0-9_.-]{1,100}$`)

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
	default:
		return ""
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
		return domain.NewError(domain.CodeForbidden, "only GitHub release and pull request reads are allowed")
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
	return nil
}
