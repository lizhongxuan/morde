package worker

import (
	"testing"

	"morde/server/internal/app"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
)

func TestCloudDSHToolResourceClaimsUseServerDefinitions(t *testing.T) {
	value := task.Task{ID: "q1234567", WorkspaceID: "w1234567", HostID: "h1234567"}
	definitions := []app.AgentToolDefinition{
		{ModelTool: app.ModelTool{Name: cloudDSHDelegateToolName}},
		{ModelTool: app.ModelTool{Name: cloudDSHJobMessageToolName}},
		{ModelTool: app.ModelTool{Name: cloudDSHJobCancelToolName}},
		{ModelTool: app.ModelTool{Name: "file_write"}, RequiredScope: identity.ScopeComputerOperate},
		{ModelTool: app.ModelTool{Name: "shell_exec"}, RequiredScope: identity.ScopeComputerOperate},
		{ModelTool: app.ModelTool{Name: "morde_hub_command_i7654321_v5"}, RequiredScope: identity.ScopeComputerOperate},
		{ModelTool: app.ModelTool{Name: "mcp_write"}, MCPConnectorID: "k1234567"},
		{ModelTool: app.ModelTool{Name: "morde_read_task_attachment"}, RequiredScope: identity.ScopeTaskRead},
		{ModelTool: app.ModelTool{Name: "unknown_writer"}, RequiredScope: identity.ScopeTaskSubmit},
	}
	for _, controlTool := range []string{cloudDSHDelegateToolName, cloudDSHJobMessageToolName, cloudDSHJobCancelToolName} {
		claims, err := cloudDSHToolResourceClaims(value, definitions, controlTool, []byte(`{}`))
		if err != nil || claims == nil || len(claims) != 0 {
			t.Fatalf("control tool %s claims=%+v err=%v; want explicit unscoped claim", controlTool, claims, err)
		}
	}
	fileClaims, err := cloudDSHToolResourceClaims(value, definitions, "file_write", []byte(`{"workspace_id":"w1234567","path":"src/main.go","content":"x"}`))
	if err != nil || len(fileClaims) != 1 || fileClaims[0].Kind != "workspace_path" {
		t.Fatalf("file write claims=%+v err=%v", fileClaims, err)
	}
	shellClaims, err := cloudDSHToolResourceClaims(value, definitions, "shell_exec", []byte(`{"workspace_id":"w1234567","command":"make test"}`))
	if err != nil || len(shellClaims) != 1 || shellClaims[0].Kind != "workspace" ||
		!app.AgentToolResourceClaimsConflict(fileClaims[0], shellClaims[0]) {
		t.Fatalf("shell claims=%+v err=%v; want overlap with workspace file", shellClaims, err)
	}

	deviceClaims, err := cloudDSHToolResourceClaims(value, definitions, "morde_hub_command_i7654321_v5", []byte(`{"command":"pwd","timeout_ms":1000}`))
	if err != nil || len(deviceClaims) != 1 || deviceClaims[0].Kind != "device" || deviceClaims[0].ResourceID != "i7654321" {
		t.Fatalf("Hub claims=%+v err=%v", deviceClaims, err)
	}
	connectorClaims, err := cloudDSHToolResourceClaims(value, definitions, "mcp_write", []byte(`{}`))
	if err != nil || len(connectorClaims) != 1 || connectorClaims[0].Kind != "connector" || connectorClaims[0].ResourceID != "k1234567" {
		t.Fatalf("MCP claims=%+v err=%v", connectorClaims, err)
	}
	readClaims, err := cloudDSHToolResourceClaims(value, definitions, "morde_read_task_attachment", []byte(`{}`))
	if err != nil || readClaims == nil || len(readClaims) != 0 {
		t.Fatalf("read claims=%+v err=%v; want explicit empty scope", readClaims, err)
	}
	unknownClaims, err := cloudDSHToolResourceClaims(value, definitions, "unknown_writer", []byte(`{}`))
	if err != nil || len(unknownClaims) != 1 || unknownClaims[0].Kind != "task" {
		t.Fatalf("unknown writer claims=%+v err=%v; want Task-wide fallback", unknownClaims, err)
	}
}
