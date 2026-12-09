package worker

import (
	"bytes"
	"encoding/json"
	"testing"

	"morde/server/internal/app"
)

func TestPlanCheckpointRestoresOnlyExactPrePlanToolSchema(t *testing.T) {
	prior := app.AgentToolDefinition{ModelTool: app.ModelTool{Name: "morde_current_conversation_history_search",
		Description: "Search authorized conversation history.",
		Parameters:  []byte(`{"type":"object","properties":{"query":{"type":"string"}},"required":["query"],"additionalProperties":false}`)}}
	current := prior
	current.Description += " Include morde_plan_step_id for the current persisted plan step that owns this read and copy morde_plan_revision exactly from the current plan."
	current.Parameters = []byte(`{"type":"object","properties":{"query":{"type":"string"},"morde_plan_step_id":{"type":"string","pattern":"^[A-Za-z0-9][A-Za-z0-9_-]{0,39}$","description":"ID of the current persisted plan step this read supports."},"morde_plan_revision":{"type":"integer","enum":[1],"description":"Current persisted plan revision; copy the provided value exactly."}},"required":["query","morde_plan_step_id","morde_plan_revision"],"additionalProperties":false}`)
	raw, err := json.Marshal(cloudDSHToolPayload([]app.AgentToolDefinition{prior})[0])
	if err != nil {
		t.Fatal(err)
	}
	candidates := cloudDSHPrePlanToolCandidates(current)
	matched := false
	for _, candidate := range candidates {
		match, err := cloudDSHCheckpointMatchesToolDefinition(raw, candidate)
		if err != nil {
			t.Fatal(err)
		}
		matched = matched || match
	}
	if !matched {
		t.Fatal("a previously pinned tool lost its exact pre-plan schema")
	}

	changed := prior
	changed.Parameters = []byte(`{"type":"object","properties":{"query":{"type":"integer"}},"required":["query"],"additionalProperties":false}`)
	changedRaw, err := json.Marshal(cloudDSHToolPayload([]app.AgentToolDefinition{changed})[0])
	if err != nil {
		t.Fatal(err)
	}
	for _, candidate := range candidates {
		match, err := cloudDSHCheckpointMatchesToolDefinition(changedRaw, candidate)
		if err != nil || match {
			t.Fatal("a different business schema was accepted as a pinned tool")
		}
	}
	current.Parameters = []byte(`{"type":"object","properties":{"morde_plan_step_id":{"type":"string","pattern":"^[A-Za-z0-9][A-Za-z0-9_-]{0,39}$","description":"ID of the current persisted plan step this read supports.","unexpected":true},"morde_plan_revision":{"type":"integer","enum":[1],"description":"Current persisted plan revision; copy the provided value exactly."}},"required":["morde_plan_step_id","morde_plan_revision"],"additionalProperties":false}`)
	if len(cloudDSHPrePlanToolCandidates(current)) != 0 {
		t.Fatal("a non-server selector schema was accepted")
	}
}

func TestCheckpointChildUsesOnlyAuthorizedPinnedDefinition(t *testing.T) {
	prior := app.AgentToolDefinition{ModelTool: app.ModelTool{Name: "morde_current_conversation_history_search",
		Description: "Search authorized conversation history.",
		Parameters:  []byte(`{"type":"object","properties":{"query":{"type":"string"}},"required":["query"],"additionalProperties":false}`)}}
	current := prior
	current.Description += " Include morde_plan_step_id for the current persisted plan step that owns this read and copy morde_plan_revision exactly from the current plan."
	current.Parameters = []byte(`{"type":"object","properties":{"query":{"type":"string"},"morde_plan_step_id":{"type":"string","pattern":"^[A-Za-z0-9][A-Za-z0-9_-]{0,39}$","description":"ID of the current persisted plan step this read supports."},"morde_plan_revision":{"type":"integer","enum":[1],"description":"Current persisted plan revision; copy the provided value exactly."}},"required":["query","morde_plan_step_id","morde_plan_revision"],"additionalProperties":false}`)
	payload := func(definition app.AgentToolDefinition) json.RawMessage {
		t.Helper()
		raw, err := json.Marshal(cloudDSHToolPayload([]app.AgentToolDefinition{definition})[0])
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	selected, err := cloudDSHDefinitionsFromCheckpointToolPayload([]app.AgentToolDefinition{current}, []json.RawMessage{payload(prior)}, false, false)
	if err != nil || len(selected) != 1 {
		t.Fatalf("authorized pinned definition was not recovered: %v", err)
	}
	child := cloudDSHFilterToolDefinitionsBySelection([]app.AgentToolDefinition{current}, selected)
	if len(child) != 1 || child[0].Description != selected[0].Description || !bytes.Equal(child[0].Parameters, selected[0].Parameters) {
		t.Fatal("child tool definition differs from its pinned parent")
	}
	for _, changed := range []app.AgentToolDefinition{
		{ModelTool: app.ModelTool{Name: prior.Name, Description: "Unrelated description", Parameters: prior.Parameters}},
		{ModelTool: app.ModelTool{Name: prior.Name, Description: prior.Description, Parameters: []byte(`{"type":"object","properties":{"query":{"type":"integer"}},"additionalProperties":false}`)}},
	} {
		if _, err := cloudDSHDefinitionsFromCheckpointToolPayload([]app.AgentToolDefinition{current}, []json.RawMessage{payload(changed)}, false, false); err == nil {
			t.Fatal("a same-name tool with an unrecognized schema or description was accepted")
		}
	}
}
