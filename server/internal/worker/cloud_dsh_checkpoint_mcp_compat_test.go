package worker

import (
	"encoding/json"
	"testing"

	"morde/server/internal/app"
)

func TestCloudDSHMCPDiscoverRestoresLegacyFullCatalogSchema(t *testing.T) {
	current := app.CloudDSHMCPDiscoverToolDefinition()
	legacy := app.CloudDSHLegacySelectedMCPDiscoverToolDefinition()
	if string(current.Parameters) == string(legacy.Parameters) || current.Description == legacy.Description {
		t.Fatal("fixture must distinguish current paged discovery from the pinned legacy schema")
	}
	payload, err := json.Marshal(cloudDSHToolPayload([]app.AgentToolDefinition{legacy})[0])
	if err != nil {
		t.Fatal(err)
	}
	selected, err := cloudDSHDefinitionsFromCheckpointToolPayload([]app.AgentToolDefinition{current}, []json.RawMessage{payload}, false, false)
	if err != nil || len(selected) != 1 || selected[0].Description != legacy.Description ||
		string(selected[0].Parameters) != string(legacy.Parameters) {
		t.Fatalf("legacy MCP discovery checkpoint was not restored: selected=%+v err=%v", selected, err)
	}
}
