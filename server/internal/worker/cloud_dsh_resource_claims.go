package worker

import (
	"strings"

	"morde/server/internal/app"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
)

func cloudDSHNoExternalResourceClaims() *[]app.AgentToolResourceClaim {
	claims := []app.AgentToolResourceClaim{}
	return &claims
}

// cloudDSHToolResourceClaims assigns a write scope using the server-owned
// definition that was offered to this session. A model-supplied scope is never
// accepted. Unclassified tools receive a Task-wide claim.
func cloudDSHToolResourceClaims(value task.Task, definitions []app.AgentToolDefinition, name string,
	arguments []byte) ([]app.AgentToolResourceClaim, error) {
	for _, definition := range definitions {
		if definition.Name != name {
			continue
		}
		definition.WriteScope = cloudDSHToolWriteScope(definition)
		if strings.HasPrefix(name, "morde_hub_") && definition.WriteScope == app.AgentToolWriteScopeDevice {
			definition.ResourceID = cloudDSHHubResourceID(name)
		}
		return app.AgentToolDefinitionResourceClaims(value, definition, arguments)
	}
	return app.AgentToolDefinitionResourceClaims(value, app.AgentToolDefinition{}, arguments)
}

func cloudDSHToolWriteScope(definition app.AgentToolDefinition) app.AgentToolWriteScope {
	if definition.WriteScope != "" {
		return definition.WriteScope
	}
	name := definition.Name
	if name == cloudDSHDelegateToolName || cloudDSHJobTool(name) || name == cloudDSHResultEvidenceToolName {
		// These tools mutate their own durable Task/Agent control records. Their
		// state changes have dedicated idempotency and session fences, and must not
		// hold a Task-wide external-resource claim while a delegated Agent runs.
		return app.AgentToolWriteScopeControl
	}
	if definition.MCPConnectorID != "" {
		return app.AgentToolWriteScopeConnector
	}
	switch name {
	case "file_read", "file_list", "file_find", "browser_snapshot", "browser_observe_field", "browser_screenshot",
		"desktop_screenshot", "window_list", "morde_workspace_list", "morde_workspace_read",
		"morde_workspace_read_range", "morde_workspace_search", "morde_read_task_attachment":
		return app.AgentToolWriteScopeReadOnly
	case "file_write", "morde_workspace_write":
		return app.AgentToolWriteScopeWorkspaceFile
	case "shell_exec":
		return app.AgentToolWriteScopeWorkspace
	case "browser_open_tab", "browser_navigate", "browser_prepare_user_handoff", "browser_click", "browser_type",
		"browser_press_key", "desktop_click", "desktop_type", "desktop_press_key", "window_activate":
		return app.AgentToolWriteScopeHost
	}
	if strings.HasPrefix(name, "morde_hub_file_fetch_") {
		return app.AgentToolWriteScopeReadOnly
	}
	if strings.HasPrefix(name, "morde_hub_") {
		return app.AgentToolWriteScopeDevice
	}
	switch definition.RequiredScope {
	case identity.ScopeComputerObserve, identity.ScopeTaskRead:
		return app.AgentToolWriteScopeReadOnly
	case identity.ScopeComputerOperate:
		return app.AgentToolWriteScopeHost
	default:
		return ""
	}
}

func cloudDSHHubResourceID(name string) string {
	parts := strings.Split(name, "_")
	if len(parts) < 2 || !strings.HasPrefix(parts[len(parts)-1], "v") {
		return ""
	}
	return parts[len(parts)-2]
}
