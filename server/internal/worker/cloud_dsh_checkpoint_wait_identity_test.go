package worker

import (
	"encoding/json"
	"testing"

	"morde/server/internal/app"
)

func TestCloudDSHCheckpointWaitToolIdentity(t *testing.T) {
	wait := app.AgentToolDefinition{ModelTool: app.ModelTool{
		Name: app.CloudDSHTaskWaitToolName, Description: "Wait for a condition.",
		Parameters: json.RawMessage(`{"type":"object","properties":{},"required":[],"additionalProperties":false}`),
	}, WaitCapable: true}
	definitions := []app.AgentToolDefinition{wait, cloudDSHReadTool()}

	checkpoint := func(tools []map[string]any) []byte {
		return cloudDSHCheckpointPayload("session_1", 0,
			cloudDSHCheckpointEvent{Sequence: 0, Type: "request/header", Data: map[string]any{
				"header": map[string]any{"tools": tools},
			}})
	}
	assertSelection := func(t *testing.T, tools []map[string]any, wantMatch bool) {
		t.Helper()
		header, _, err := cloudDSHCheckpointToolSelection(checkpoint(tools), definitions)
		if wantMatch && (err != nil || !header) {
			t.Fatalf("matching checkpoint rejected: header=%v err=%v", header, err)
		}
		if !wantMatch && err == nil {
			t.Fatal("changed checkpoint tool definitions were accepted")
		}
	}

	t.Run("full runtime definition", func(t *testing.T) {
		assertSelection(t, cloudDSHToolPayload(definitions), true)
	})
	t.Run("model-visible header", func(t *testing.T) {
		tools := cloudDSHToolPayload(definitions)
		delete(tools[0], "wait_capable")
		assertSelection(t, tools, true)
	})
	t.Run("changed description", func(t *testing.T) {
		tools := cloudDSHToolPayload(definitions)
		delete(tools[0], "wait_capable")
		tools[0]["description"] = "Different authority."
		assertSelection(t, tools, false)
	})
	t.Run("unexpected wait capability", func(t *testing.T) {
		tools := cloudDSHToolPayload(definitions)
		delete(tools[0], "wait_capable")
		tools[1]["wait_capable"] = true
		assertSelection(t, tools, false)
	})
	t.Run("removed tool", func(t *testing.T) {
		removed := cloudDSHReadTool()
		payload := checkpoint(cloudDSHToolPayload([]app.AgentToolDefinition{removed}))
		if _, _, err := cloudDSHCheckpointToolSelection(payload, definitions[:1]); err == nil {
			t.Fatal("checkpoint tool no longer authorized by the current catalog was accepted")
		}
	})

	full, valid := cloudDSHToolDefinitionsSummary(definitions)
	withoutWait := append([]app.AgentToolDefinition(nil), definitions...)
	withoutWait[0].WaitCapable = false
	weaker, weakerValid := cloudDSHToolDefinitionsSummary(withoutWait)
	if !valid || !weakerValid || full == weaker {
		t.Fatal("recovery identity did not retain the wait capability")
	}
}

func TestCloudDSHCheckpointWaitToolRestoresPinnedDefinition(t *testing.T) {
	current := app.CloudDSHTaskWaitDefinition()
	legacy := app.CloudDSHLegacyTaskWaitToolDefinition()
	for _, definition := range []app.AgentToolDefinition{current, legacy} {
		for _, modelVisible := range []bool{false, true} {
			tool := cloudDSHToolPayload([]app.AgentToolDefinition{definition})[0]
			if modelVisible {
				delete(tool, "wait_capable")
			}
			payload, err := json.Marshal(tool)
			if err != nil {
				t.Fatal(err)
			}
			selected, err := cloudDSHDefinitionsFromCheckpointToolPayload([]app.AgentToolDefinition{current}, []json.RawMessage{payload}, false, false)
			if err != nil || len(selected) != 1 || selected[0].Description != definition.Description || !selected[0].WaitCapable {
				t.Fatalf("restore pinned wait tool (model visible %t): selected=%v err=%v", modelVisible, selected, err)
			}
			tool["description"] = "Changed after the checkpoint."
			payload, err = json.Marshal(tool)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := cloudDSHDefinitionsFromCheckpointToolPayload([]app.AgentToolDefinition{current}, []json.RawMessage{payload}, false, false); err == nil {
				t.Fatal("restored a changed wait tool definition")
			}
		}
	}
}
