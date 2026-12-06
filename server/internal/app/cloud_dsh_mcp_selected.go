package app

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/google/jsonschema-go/jsonschema"

	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
)

const (
	cloudDSHMCPDiscoverToolName             = "mcp_discover"
	cloudDSHMCPCallToolName                 = "mcp_call"
	cloudDSHMCPResolveIssueBaselineToolName = "resolve_issue_baseline"
	githubMCPRemoteHostname                 = "api.githubcopilot.com"
	githubMCPReadonlyHeader                 = "X-Mcp-Readonly"
	githubMCPToolsHeader                    = "X-Mcp-Tools"
	githubMCPReadonlyTools                  = "get_me,get_file_contents,issue_read,pull_request_read,search_code,search_commits,search_issues,search_pull_requests,search_repositories"
)

var ErrCloudDSHSelectedMCPToolCapacity = errors.New("selected MCP tools do not fit the Task tool catalog")

const (
	cloudDSHMCPDiscoveryDefaultLimit = 16
	cloudDSHMCPDiscoveryMaxLimit     = 32
	cloudDSHMCPDiscoveryMaxOffset    = 256
	cloudDSHMCPDiscoveryMaxQuery     = 256
)

// TaskMCPSelectionStore resolves user selections only under the current Task
// and Agent lease. A grant or schema must never outlive its source revision.
type TaskMCPSelectionStore interface {
	ListSelectedTaskMCPConnectors(context.Context, task.Task) ([]string, error)
	GrantSelectedTaskMCPConnector(context.Context, task.Task, string) (TaskMCPConnectorGrant, error)
	PinSelectedTaskMCPSchema(context.Context, task.Task, string, int64, []byte, []byte) (TaskMCPConnectorGrant, error)
}

func (b *CloudDSHToolBroker) selectedMCPDefinitions(claimed task.Task) []AgentToolDefinition {
	if b.mcpClient == nil || b.mcpCredentials == nil {
		return nil
	}
	if _, ok := b.store.(TaskMCPSelectionStore); !ok {
		return nil
	}
	principal := identity.Principal{Kind: identity.Kind(claimed.Authorization.Kind), Scopes: agentScopeSnapshot(claimed.Authorization.Scopes)}
	if !principal.HasScope(identity.ScopeMCPControl) {
		return nil
	}
	return []AgentToolDefinition{
		CloudDSHMCPDiscoverToolDefinition(),
		{ModelTool: ModelTool{Name: cloudDSHMCPCallToolName,
			Description: "Call a previously discovered tool on a selected MCP connector using its published input schema. For repository-scoped GitHub, resolve_issue_baseline may bind prior approved Issue, exact commit/tree, and source-file reads to this Task's unchanged Workspace snapshot.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"connector_id":{"type":"string"},"tool_name":{"type":"string"},"arguments":{"type":"object"}},"required":["connector_id","tool_name","arguments"],"additionalProperties":false}`)},
			RequiredScope: identity.ScopeMCPControl},
	}
}

// CloudDSHMCPDiscoverToolDefinition is the current bounded discovery schema.
// Omitting query retains the full-catalog behavior for checkpointed legacy calls.
func CloudDSHMCPDiscoverToolDefinition() AgentToolDefinition {
	return AgentToolDefinition{ModelTool: ModelTool{Name: cloudDSHMCPDiscoverToolName,
		Description: "Always include query. Without connector_id, use an empty query to list the user's selected connectors. With connector_id, use an empty query to list the first page or a search phrase to find tools by published name or description; follow next_offset with the exact catalog_sha256 for each next page. Omitting query uses the legacy full-catalog response only for an existing checkpoint.",
		Parameters:  json.RawMessage(`{"type":"object","properties":{"connector_id":{"type":"string"},"query":{"type":"string","maxLength":256},"offset":{"type":"integer","minimum":0,"maximum":256},"limit":{"type":"integer","minimum":1,"maximum":32},"catalog_sha256":{"type":"string","pattern":"^[0-9a-f]{64}$"}},"required":["query"],"additionalProperties":false}`)},
		RequiredScope: identity.ScopeMCPControl}
}

// CloudDSHLegacySelectedMCPDiscoverToolDefinition reproduces the schema pinned
// by checkpoints created before bounded MCP discovery was added.
func CloudDSHLegacySelectedMCPDiscoverToolDefinition() AgentToolDefinition {
	return AgentToolDefinition{ModelTool: ModelTool{Name: cloudDSHMCPDiscoverToolName,
		Description: "List the user's selected MCP connectors, or discover the tools on one selected connector when needed.",
		Parameters:  json.RawMessage(`{"type":"object","properties":{"connector_id":{"type":"string"}},"additionalProperties":false}`)},
		RequiredScope: identity.ScopeMCPControl}
}

type selectedMCPRequest struct {
	ConnectorID   string          `json:"connector_id"`
	ToolName      string          `json:"tool_name"`
	Arguments     json.RawMessage `json:"arguments"`
	Query         *string         `json:"query"`
	Offset        *int            `json:"offset"`
	Limit         *int            `json:"limit"`
	CatalogSHA256 *string         `json:"catalog_sha256"`
}

type selectedMCPDiscoveryOptions struct {
	query         string
	offset        int
	limit         int
	legacyFull    bool
	catalogSHA256 string
}

func selectedMCPFailure(ctx context.Context, err error) (AgentToolResult, error) {
	if ctx.Err() != nil {
		return AgentToolResult{}, ctx.Err()
	}
	if domain.CodeOf(err) == domain.CodeUnauthenticated {
		return AgentToolResult{}, err
	}
	return AgentToolResult{Status: AgentToolFailed, Output: "所选 MCP 连接器暂不可用或权限已变化，请检查连接后再试。"}, nil
}

func (b *CloudDSHToolBroker) executeSelectedMCP(ctx context.Context, claimed task.Task, call ModelToolCall,
	recovering bool, checkpointOutput *string) (AgentToolResult, error) {
	selections, ok := b.store.(TaskMCPSelectionStore)
	if !ok || b.mcpClient == nil || b.mcpCredentials == nil {
		return AgentToolResult{Status: AgentToolFailed, Output: "MCP 连接器服务暂不可用。"}, nil
	}
	details, err := b.currentServerTask(ctx, claimed)
	if err != nil {
		return AgentToolResult{}, err
	}
	raw, err := validateAgentToolArguments(call.Arguments)
	if err != nil {
		return AgentToolResult{Status: AgentToolFailed, Output: "MCP 工具参数无效。"}, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var request selectedMCPRequest
	if decoder.Decode(&request) != nil {
		return AgentToolResult{Status: AgentToolFailed, Output: "MCP 工具参数无效。"}, nil
	}
	isDiscover := call.Name == cloudDSHMCPDiscoverToolName
	isCall := call.Name == cloudDSHMCPCallToolName
	if !isDiscover && !isCall ||
		isDiscover && (request.ToolName != "" || len(request.Arguments) != 0) ||
		isCall && (request.Query != nil || request.Offset != nil || request.Limit != nil || request.CatalogSHA256 != nil) {
		return AgentToolResult{Status: AgentToolFailed, Output: "MCP 工具参数无效。"}, nil
	}
	if isDiscover && request.ConnectorID == "" {
		if request.Query != nil && strings.TrimSpace(*request.Query) != "" ||
			request.Offset != nil || request.Limit != nil || request.CatalogSHA256 != nil {
			return AgentToolResult{Status: AgentToolFailed, Output: "列出已选连接器时不能附带工具目录查询参数。"}, nil
		}
		ids, err := selections.ListSelectedTaskMCPConnectors(ctx, details.Task)
		if err != nil {
			return selectedMCPFailure(ctx, err)
		}
		output, err := json.Marshal(struct {
			ConnectorIDs []string `json:"connector_ids"`
		}{ConnectorIDs: ids})
		if err != nil {
			return AgentToolResult{}, err
		}
		return AgentToolResult{Status: AgentToolSucceeded, Output: string(output)}, nil
	}
	if !domain.ValidMCPConnectorID(request.ConnectorID) {
		return AgentToolResult{Status: AgentToolFailed, Output: "MCP 连接器标识无效。"}, nil
	}
	if isCall && (request.ToolName == "" || len(request.ToolName) > 128 ||
		!validUTF8(request.ToolName) || len(request.Arguments) == 0) {
		return AgentToolResult{Status: AgentToolFailed, Output: "MCP 工具参数无效。"}, nil
	}
	var discovery selectedMCPDiscoveryOptions
	if isDiscover {
		var valid bool
		discovery, valid = selectedMCPDiscoveryOptionsForRequest(request)
		if !valid {
			return AgentToolResult{Status: AgentToolFailed, Output: "MCP 工具目录查询参数无效。"}, nil
		}
	}
	grant, err := selections.GrantSelectedTaskMCPConnector(ctx, details.Task, request.ConnectorID)
	if err != nil {
		return selectedMCPFailure(ctx, err)
	}
	if call.Name == cloudDSHMCPCallToolName && request.ToolName == cloudDSHMCPResolveIssueBaselineToolName {
		return b.executeSelectedGitHubIssueBaseline(ctx, details, call, grant, request.Arguments, recovering, checkpointOutput)
	}
	if isDiscover {
		return b.discoverSelectedMCP(ctx, details.Task, selections, grant, discovery)
	}
	arguments, err := validateAgentToolArguments(string(request.Arguments))
	if err != nil || validateTaskMCPConnectorToolSchema(grant.ToolSchema, grant.ToolSchemaSHA256) != nil {
		return AgentToolResult{Status: AgentToolFailed, Output: "请先发现该连接器的工具，并提供有效参数。"}, nil
	}
	var tools []MCPConnectorToolDefinition
	if json.Unmarshal(grant.ToolSchema, &tools) != nil {
		return AgentToolResult{Status: AgentToolFailed, Output: "MCP 工具目录无效，请重新检查连接。"}, nil
	}
	var selected *MCPConnectorToolDefinition
	for index := range tools {
		if tools[index].Name == request.ToolName {
			selected = &tools[index]
			break
		}
	}
	if selected == nil {
		return AgentToolResult{Status: AgentToolFailed, Output: "该工具不在已发现的连接器目录中。"}, nil
	}
	if err := validateSelectedMCPArguments(selected.InputSchema, arguments); err != nil {
		return AgentToolResult{Status: AgentToolFailed, Output: "MCP 工具参数与已发现的输入要求不符。"}, nil
	}
	alias := cloudDSHMCPToolName(request.ConnectorID, selected.Name)
	definition := AgentToolDefinition{ModelTool: ModelTool{Name: alias, Parameters: selected.InputSchema},
		RequiredScope: identity.ScopeMCPControl, MCPConnectorID: request.ConnectorID, MCPRemoteToolName: selected.Name}
	call.Name, call.Arguments = alias, string(arguments)
	result, err := b.executeMCP(ctx, details, call, arguments, definition, recovering, checkpointOutput)
	if err != nil && !recovering && (domain.CodeOf(err) == domain.CodeForbidden || domain.CodeOf(err) == domain.CodeNotFound ||
		domain.CodeOf(err) == domain.CodeConflict || domain.CodeOf(err) == domain.CodeUnsupported) {
		if operations, ok := b.store.(MCPConnectorOperationStore); ok {
			_, lookupErr := operations.GetMCPConnectorOperation(ctx, details.Task.OwnerID, details.Task.ID, request.ConnectorID, agentOperationKey(call.CallID))
			if domain.CodeOf(lookupErr) == domain.CodeNotFound {
				return selectedMCPFailure(ctx, err)
			}
		}
	}
	return result, err
}

func (b *CloudDSHToolBroker) executeSelectedGitHubIssueBaseline(ctx context.Context, details TaskDetails, call ModelToolCall,
	grant TaskMCPConnectorGrant, raw json.RawMessage, recovering bool, checkpointOutput *string) (AgentToolResult, error) {
	current := details.Task
	step, err := newMCPToolTaskStep(details, call, task.StepRunning,
		"Resolve approved GitHub Issue baseline", "Checking exact read receipts and the unchanged Task Workspace snapshot.")
	if err != nil {
		return AgentToolResult{}, err
	}
	usage := cloneTaskUsage(current.Usage)
	if usage.ToolCalls < 0 || usage.ToolCalls > current.Budget.ToolCalls {
		return AgentToolResult{}, domain.NewError(domain.CodeQuotaExceeded, "task tool call usage is invalid")
	}
	if usage.ToolCalls >= current.Budget.ToolCalls {
		step.Status, step.Summary = task.StepWaitingUser, "The task tool call budget is exhausted."
		if err := b.commitProgress(ctx, current, step, usage, task.StatusWaitingUser, "tool_call_budget", "task.waiting_user", nil); err != nil {
			return AgentToolResult{}, err
		}
		return AgentToolResult{Status: AgentToolNeedsUser}, nil
	}
	usage.ToolCalls++
	if err := b.commitProgress(ctx, current, step, usage, task.StatusRunning, "", "task.step", map[string]any{
		"tool": cloudDSHMCPResolveIssueBaselineToolName, "operation_key": agentOperationKey(call.CallID), "phase": "prepare",
	}); err != nil {
		return AgentToolResult{}, err
	}
	current.Usage = usage
	result, err := b.resolveSelectedGitHubIssueBaseline(ctx, current, grant, raw)
	if err != nil {
		return AgentToolResult{}, err
	}
	if recovering && checkpointOutput != nil && *checkpointOutput != dshToolResultText(result) {
		result = AgentToolResult{Status: AgentToolFailed, Output: "已有 Issue 基线回执与当前已批准读取不一致，不能复用旧结果。"}
	}
	return b.commitMCPResult(ctx, current, step, usage, cloudDSHMCPResolveIssueBaselineToolName, result)
}

func selectedMCPDiscoveryOptionsForRequest(request selectedMCPRequest) (selectedMCPDiscoveryOptions, bool) {
	if request.Query == nil {
		if request.Offset != nil || request.Limit != nil || request.CatalogSHA256 != nil {
			return selectedMCPDiscoveryOptions{}, false
		}
		return selectedMCPDiscoveryOptions{legacyFull: true}, true
	}
	query := strings.TrimSpace(*request.Query)
	if len(query) > cloudDSHMCPDiscoveryMaxQuery*utf8.UTFMax || !validUTF8(query) ||
		utf8.RuneCountInString(query) > cloudDSHMCPDiscoveryMaxQuery || strings.IndexFunc(query, unicode.IsControl) >= 0 {
		return selectedMCPDiscoveryOptions{}, false
	}
	offset := 0
	if request.Offset != nil {
		offset = *request.Offset
	}
	if offset < 0 || offset > cloudDSHMCPDiscoveryMaxOffset {
		return selectedMCPDiscoveryOptions{}, false
	}
	limit := cloudDSHMCPDiscoveryDefaultLimit
	if request.Limit != nil {
		limit = *request.Limit
	}
	if limit < 1 || limit > cloudDSHMCPDiscoveryMaxLimit {
		return selectedMCPDiscoveryOptions{}, false
	}
	catalogSHA256 := ""
	if request.CatalogSHA256 != nil {
		catalogSHA256 = *request.CatalogSHA256
		if len(catalogSHA256) != 64 {
			return selectedMCPDiscoveryOptions{}, false
		}
		if _, err := hex.DecodeString(catalogSHA256); err != nil || catalogSHA256 != strings.ToLower(catalogSHA256) {
			return selectedMCPDiscoveryOptions{}, false
		}
	}
	if offset > 0 && catalogSHA256 == "" {
		return selectedMCPDiscoveryOptions{}, false
	}
	return selectedMCPDiscoveryOptions{query: query, offset: offset, limit: limit, catalogSHA256: catalogSHA256}, true
}

func selectedMCPToolMatchesQuery(tool MCPConnectorToolDefinition, query string) bool {
	if query == "" {
		return true
	}
	needle := strings.ToLower(query)
	return strings.Contains(strings.ToLower(tool.Name), needle) || strings.Contains(strings.ToLower(tool.Description), needle)
}

func selectedMCPFilterTools(tools []MCPConnectorToolDefinition, query string) []MCPConnectorToolDefinition {
	filtered := make([]MCPConnectorToolDefinition, 0, len(tools))
	for _, tool := range tools {
		if selectedMCPToolMatchesQuery(tool, query) {
			filtered = append(filtered, tool)
		}
	}
	return filtered
}

func (b *CloudDSHToolBroker) discoverSelectedMCP(ctx context.Context, value task.Task, selections TaskMCPSelectionStore,
	grant TaskMCPConnectorGrant, options selectedMCPDiscoveryOptions) (AgentToolResult, error) {
	connectors, ok := b.store.(MCPConnectorStore)
	if !ok {
		return AgentToolResult{Status: AgentToolFailed, Output: "MCP 连接器服务暂不可用。"}, nil
	}
	if err := authorizeTaskMCPProjectConnector(ctx, b.store, value, grant); err != nil {
		return selectedMCPFailure(ctx, err)
	}
	connector, err := connectors.GetMCPConnector(ctx, grant.ConnectorOwnerID, grant.ConnectorID)
	if err != nil || !connector.Enabled || connector.Revision != grant.ConnectorRevision || connector.CredentialVersion != grant.CredentialVersion {
		return selectedMCPFailure(ctx, err)
	}
	headers, err := b.mcpCredentials.CredentialHeaders(ctx, connector)
	if err != nil {
		return selectedMCPFailure(ctx, err)
	}
	headers = githubMCPConnectorHeaders(connector, headers)
	current, err := selections.GrantSelectedTaskMCPConnector(ctx, value, grant.ConnectorID)
	if err != nil || current.GrantVersion != grant.GrantVersion || current.ConnectorRevision != grant.ConnectorRevision ||
		current.CredentialVersion != grant.CredentialVersion {
		return selectedMCPFailure(ctx, err)
	}
	tools, err := b.mcpClient.ListTools(ctx, connector.EndpointURL, headers)
	if err != nil {
		return selectedMCPFailure(ctx, err)
	}
	tools = filterScopedGitHubMCPTools(connector, tools)
	encoded, digest, err := canonicalMCPToolSchema(tools)
	if err != nil {
		return AgentToolResult{Status: AgentToolFailed, Output: "MCP 连接器返回的工具目录无效。"}, nil
	}
	var canonicalTools []MCPConnectorToolDefinition
	if json.Unmarshal(encoded, &canonicalTools) != nil {
		return AgentToolResult{Status: AgentToolFailed, Output: "MCP 连接器返回的工具目录无效。"}, nil
	}
	for _, tool := range canonicalTools {
		if _, err := resolveSelectedMCPSchema(tool.InputSchema); err != nil {
			return AgentToolResult{Status: AgentToolFailed, Output: "MCP 工具目录包含不受支持的输入要求。"}, nil
		}
	}
	if options.catalogSHA256 != "" && options.catalogSHA256 != hex.EncodeToString(digest) {
		output, marshalErr := json.Marshal(struct {
			Status        string `json:"status"`
			Message       string `json:"message"`
			CatalogSHA256 string `json:"catalog_sha256"`
			RestartOffset int    `json:"restart_offset"`
		}{Status: "catalog_changed", Message: "工具目录已变化，请使用新摘要从第一页重新查询。",
			CatalogSHA256: hex.EncodeToString(digest), RestartOffset: 0})
		if marshalErr != nil {
			return AgentToolResult{}, marshalErr
		}
		return AgentToolResult{Status: AgentToolFailed, Output: string(output)}, nil
	}
	if _, err := selections.PinSelectedTaskMCPSchema(ctx, value, grant.ConnectorID, grant.GrantVersion, encoded, digest); err != nil {
		return selectedMCPFailure(ctx, err)
	}
	if !options.legacyFull {
		matched := selectedMCPFilterTools(canonicalTools, options.query)
		localTools := selectedMCPFilterTools(githubIssueBaselineLocalTools(connector, canonicalTools), options.query)
		start := min(options.offset, len(matched))
		end := min(start+options.limit, len(matched))
		page := append([]MCPConnectorToolDefinition(nil), matched[start:end]...)
		for {
			hasMore := start+len(page) < len(matched)
			var nextOffset *int
			if hasMore {
				next := start + len(page)
				nextOffset = &next
			}
			output, marshalErr := json.Marshal(struct {
				ConnectorID   string                       `json:"connector_id"`
				CatalogSHA256 string                       `json:"catalog_sha256"`
				Total         int                          `json:"total"`
				Offset        int                          `json:"offset"`
				Limit         int                          `json:"limit"`
				Returned      int                          `json:"returned"`
				HasMore       bool                         `json:"has_more"`
				NextOffset    *int                         `json:"next_offset,omitempty"`
				Tools         []MCPConnectorToolDefinition `json:"tools"`
				LocalTools    []MCPConnectorToolDefinition `json:"local_tools,omitempty"`
			}{ConnectorID: grant.ConnectorID, CatalogSHA256: hex.EncodeToString(digest), Total: len(matched),
				Offset: options.offset, Limit: options.limit, Returned: len(page), HasMore: hasMore,
				NextOffset: nextOffset, Tools: page, LocalTools: localTools})
			if marshalErr != nil {
				return AgentToolResult{}, marshalErr
			}
			if len(output) <= maxAgentToolOutputBytes {
				return AgentToolResult{Status: AgentToolSucceeded, Output: string(output)}, nil
			}
			if len(page) == 0 {
				return AgentToolResult{Status: AgentToolFailed, Output: "MCP 工具目录条目超过单次响应限制。"}, nil
			}
			page = page[:len(page)-1]
		}
	}
	output, err := json.Marshal(struct {
		ConnectorID string                       `json:"connector_id"`
		Tools       json.RawMessage              `json:"tools"`
		LocalTools  []MCPConnectorToolDefinition `json:"local_tools,omitempty"`
	}{ConnectorID: grant.ConnectorID, Tools: encoded, LocalTools: githubIssueBaselineLocalTools(connector, canonicalTools)})
	if err != nil || len(output) > maxAgentToolOutputBytes {
		return AgentToolResult{Status: AgentToolFailed, Output: "MCP 工具目录过大，无法在当前任务中使用。"}, nil
	}
	return AgentToolResult{Status: AgentToolSucceeded, Output: string(output)}, nil
}

func isGitHubMCPRemoteEndpoint(endpoint string) bool {
	parsed, err := url.Parse(endpoint)
	if err != nil || parsed == nil || !strings.EqualFold(parsed.Scheme, "https") ||
		!strings.EqualFold(strings.TrimSuffix(parsed.Hostname(), "."), githubMCPRemoteHostname) || parsed.User != nil ||
		parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" || parsed.RawFragment != "" {
		return false
	}
	if port := parsed.Port(); port != "" && port != "443" {
		return false
	}
	return true
}

func isGitHubMCPReadOnlyTool(name string) bool {
	switch name {
	case "get_me", "get_file_contents", "issue_read", "pull_request_read", "search_code", "search_commits",
		"search_issues", "search_pull_requests", "search_repositories":
		return true
	default:
		return false
	}
}

func filterGitHubMCPReadOnlyTools(endpoint string, tools []MCPConnectorToolDefinition) []MCPConnectorToolDefinition {
	if !isGitHubMCPRemoteEndpoint(endpoint) {
		return tools
	}
	filtered := make([]MCPConnectorToolDefinition, 0, len(tools))
	for _, tool := range tools {
		if isGitHubMCPReadOnlyTool(tool.Name) {
			filtered = append(filtered, tool)
		}
	}
	return filtered
}

func githubMCPRequestHeaders(endpoint string, headers http.Header) http.Header {
	if !isGitHubMCPRemoteEndpoint(endpoint) {
		return headers
	}
	readonly := headers.Clone()
	if readonly == nil {
		readonly = make(http.Header)
	}
	readonly.Set(githubMCPReadonlyHeader, "true")
	readonly.Set(githubMCPToolsHeader, githubMCPReadonlyTools)
	return readonly
}

func validateSelectedMCPArguments(rawSchema, arguments []byte) error {
	if !validAgentJSONObject(arguments, maxAgentToolArgsBytes) {
		return errors.New("MCP arguments are invalid")
	}
	resolved, err := resolveSelectedMCPSchema(rawSchema)
	if err != nil {
		return err
	}
	var input any
	if err := json.Unmarshal(arguments, &input); err != nil {
		return err
	}
	return resolved.Validate(input)
}

func resolveSelectedMCPSchema(rawSchema []byte) (*jsonschema.Resolved, error) {
	if !validAgentJSONObject(rawSchema, maxAgentToolSchemaBytes) {
		return nil, errors.New("MCP schema is invalid")
	}
	var value any
	if err := json.Unmarshal(rawSchema, &value); err != nil || !localMCPReferences(value) {
		return nil, errors.New("MCP schema has a non-local reference")
	}
	var schema jsonschema.Schema
	if err := json.Unmarshal(rawSchema, &schema); err != nil {
		return nil, err
	}
	return schema.Resolve(nil)
}

func localMCPReferences(value any) bool {
	switch item := value.(type) {
	case map[string]any:
		for key, child := range item {
			if key == "$ref" || key == "$dynamicRef" || key == "$recursiveRef" {
				ref, ok := child.(string)
				if !ok || !strings.HasPrefix(ref, "#") {
					return false
				}
			}
			if !localMCPReferences(child) {
				return false
			}
		}
	case []any:
		for _, child := range item {
			if !localMCPReferences(child) {
				return false
			}
		}
	}
	return true
}
