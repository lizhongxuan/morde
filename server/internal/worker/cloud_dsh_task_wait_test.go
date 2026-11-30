package worker

import (
	"encoding/json"
	"strings"
	"testing"

	"morde/server/internal/app"
)

func TestCloudDSHTaskWaitToolIsMarkedForCheckpointAndHiddenFromChildren(t *testing.T) {
	waitTool := app.AgentToolDefinition{ModelTool: app.ModelTool{Name: app.CloudDSHTaskWaitToolName,
		Description: "Wait for an external condition.",
		Parameters:  json.RawMessage(`{"type":"object","properties":{},"required":[],"additionalProperties":false}`)}, WaitCapable: true}
	ordinaryTool := app.AgentToolDefinition{ModelTool: app.ModelTool{Name: "read_file",
		Description: "Read a file.", Parameters: json.RawMessage(`{"type":"object","properties":{},"required":[],"additionalProperties":false}`)}}
	if !validCloudDSHToolDefinitions([]app.AgentToolDefinition{waitTool, ordinaryTool}) {
		t.Fatal("wait tool definition was rejected")
	}
	payload, err := json.Marshal(cloudDSHToolPayload([]app.AgentToolDefinition{waitTool, ordinaryTool}))
	if err != nil || !strings.Contains(string(payload), `"wait_capable":true`) {
		t.Fatalf("wait-capable metadata was not sent to the runtime: %s (%v)", payload, err)
	}
	if strings.Contains(string(payload), `"name":"read_file","description":"Read a file.","parameters":{"type":"object","properties":{},"required":[],"additionalProperties":false},"wait_capable"`) {
		t.Fatal("ordinary tools should not receive wait-capable metadata")
	}
	delegate := cloudDSHDelegateTool([]app.AgentToolDefinition{waitTool, ordinaryTool})
	if strings.Contains(string(delegate.Parameters), app.CloudDSHTaskWaitToolName) {
		t.Fatalf("child Agent was offered the root-only wait tool: %s", delegate.Parameters)
	}
	waitTool.WaitCapable = false
	if validCloudDSHToolDefinitions([]app.AgentToolDefinition{waitTool}) {
		t.Fatal("wait tool without its checkpoint marker was accepted")
	}
}
