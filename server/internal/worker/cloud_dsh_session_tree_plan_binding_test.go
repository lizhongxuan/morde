package worker

import (
	"encoding/json"
	"strings"
	"testing"

	"morde/server/internal/app"
)

func TestCloudDSHDelegatePlanSelectorsAreExposedAndStrippedFromBusinessArguments(t *testing.T) {
	base := []app.AgentToolDefinition{cloudDSHReadTool()}
	delegate := cloudDSHDelegateToolWithPlanSelectors(base)
	if !validCloudDSHToolDefinitions([]app.AgentToolDefinition{delegate}) {
		t.Fatalf("plan-aware delegate definition is invalid: %s", delegate.Parameters)
	}
	var schema struct {
		Properties map[string]json.RawMessage `json:"properties"`
		Required   []string                   `json:"required"`
	}
	if err := json.Unmarshal(delegate.Parameters, &schema); err != nil {
		t.Fatal(err)
	}
	for _, selector := range []string{"morde_plan_step_id", "morde_plan_revision"} {
		if len(schema.Properties[selector]) == 0 {
			t.Fatalf("delegate schema omitted %s: %s", selector, delegate.Parameters)
		}
		for _, required := range schema.Required {
			if required == selector {
				t.Fatalf("plan selector %s must remain optional for no-plan tasks", selector)
			}
		}
	}
	if !strings.Contains(delegate.Description, "exact morde_plan_step_id and morde_plan_revision") {
		t.Fatalf("delegate description does not explain plan selector requirement: %q", delegate.Description)
	}

	const raw = `{"title":"Collect","objective":"Record source notes","tool_names":["file_read"],"morde_plan_step_id":"collect_sources","morde_plan_revision":7}`
	arguments, definitions, stepID, planRevision, business, err := validateCloudDSHDelegateArgumentsWithPlanSelection([]byte(raw), base)
	if err != nil || arguments.Title != "Collect" || arguments.Objective != "Record source notes" ||
		stepID != "collect_sources" || planRevision != 7 || len(definitions) != 1 || definitions[0].Name != "file_read" {
		t.Fatalf("validated plan-aware delegation = args=%+v definitions=%+v step=%q revision=%d err=%v",
			arguments, definitions, stepID, planRevision, err)
	}
	var businessFields map[string]json.RawMessage
	if err := json.Unmarshal(business, &businessFields); err != nil {
		t.Fatal(err)
	}
	if _, exists := businessFields["morde_plan_step_id"]; exists {
		t.Fatalf("plan selector leaked into child business arguments: %s", business)
	}
	if _, exists := businessFields["morde_plan_revision"]; exists {
		t.Fatalf("plan revision leaked into child business arguments: %s", business)
	}
}

func TestCloudDSHDelegatePlanSelectorsRejectPartialOrInvalidSelection(t *testing.T) {
	base := []app.AgentToolDefinition{cloudDSHReadTool()}
	for _, raw := range []string{
		`{"title":"Inspect","objective":"Read","tool_names":["file_read"],"morde_plan_step_id":"inspect"}`,
		`{"title":"Inspect","objective":"Read","tool_names":["file_read"],"morde_plan_revision":2}`,
		`{"title":"Inspect","objective":"Read","tool_names":["file_read"],"morde_plan_step_id":"bad.step","morde_plan_revision":2}`,
		`{"title":"Inspect","objective":"Read","tool_names":["file_read"],"morde_plan_step_id":"inspect","morde_plan_revision":0}`,
		`{"title":"Inspect","objective":"Read","tool_names":["file_read"],"morde_plan_step_id":"inspect","morde_plan_step_id":"other","morde_plan_revision":2}`,
	} {
		if _, _, _, _, _, err := validateCloudDSHDelegateArgumentsWithPlanSelection([]byte(raw), base); err == nil {
			t.Fatalf("invalid plan selector was accepted: %s", raw)
		}
	}

	arguments, _, stepID, planRevision, business, err := validateCloudDSHDelegateArgumentsWithPlanSelection(
		[]byte(`{"title":"Inspect","objective":"Read","tool_names":["file_read"]}`), base)
	if err != nil || arguments.Title != "Inspect" || stepID != "" || planRevision != 0 || len(business) == 0 {
		t.Fatalf("legacy no-plan delegation changed: step=%q revision=%d business=%s err=%v", stepID, planRevision, business, err)
	}
}

func TestCloudDSHCheckpointDelegateCandidatesRetainLegacySchema(t *testing.T) {
	base := []app.AgentToolDefinition{cloudDSHReadTool()}
	legacy := cloudDSHLegacyDelegateTool(base)
	legacyWithPlan := cloudDSHDelegateDefinitionWithPlanSelectors(legacy)
	current := cloudDSHDelegateToolWithPlanSelectors(base)
	candidates := cloudDSHCheckpointDelegateToolCandidates(base, []app.AgentToolDefinition{legacyWithPlan})
	if len(candidates) != 4 {
		t.Fatalf("delegate checkpoint candidates = %d, want current and legacy schemas with and without plan selectors", len(candidates))
	}
	for _, definition := range []app.AgentToolDefinition{legacy, legacyWithPlan, cloudDSHDelegateTool(base), current} {
		payload, err := json.Marshal(cloudDSHToolPayload([]app.AgentToolDefinition{definition})[0])
		if err != nil {
			t.Fatal(err)
		}
		matched := false
		for _, candidate := range candidates {
			ok, err := cloudDSHCheckpointMatchesToolDefinition(payload, candidate)
			if err != nil {
				t.Fatal(err)
			}
			matched = matched || ok
		}
		if !matched {
			t.Fatalf("checkpoint candidate set rejected a supported delegate schema: %s", payload)
		}
	}
}

func TestCloudDSHCheckpointDelegateCandidatesIncludeAuthorizedChildWaitSchema(t *testing.T) {
	base := []app.AgentToolDefinition{cloudDSHReadTool(),
		{ModelTool: app.ModelTool{Name: "morde_task_plan_step_complete", Description: "Complete a plan step", Parameters: []byte(`{"type":"object"}`)}},
		{ModelTool: app.ModelTool{Name: app.CloudDSHTaskWaitToolName, Description: "Wait for an authorized event", Parameters: []byte(`{"type":"object"}`)}, WaitCapable: true},
	}
	childWait := cloudDSHDelegateToolWithChildWait(base)
	childWaitPlan := cloudDSHDelegateDefinitionWithPlanSelectors(childWait)
	candidates := cloudDSHCheckpointDelegateToolCandidates(base, []app.AgentToolDefinition{childWaitPlan})
	if !strings.Contains(string(childWait.Parameters), app.CloudDSHTaskWaitToolName) ||
		!strings.Contains(childWait.Description, "background work") || len(candidates) != 6 {
		t.Fatalf("authorized child-wait candidate was not reconstructed: candidates=%d schema=%s", len(candidates), childWait.Parameters)
	}
	for _, definition := range []app.AgentToolDefinition{childWait, childWaitPlan} {
		payload, err := json.Marshal(cloudDSHToolPayload([]app.AgentToolDefinition{definition})[0])
		if err != nil {
			t.Fatal(err)
		}
		matched := false
		for _, candidate := range candidates {
			ok, err := cloudDSHCheckpointMatchesToolDefinition(payload, candidate)
			if err != nil {
				t.Fatal(err)
			}
			matched = matched || ok
		}
		if !matched {
			t.Fatalf("authorized child-wait checkpoint schema rejected: %s", payload)
		}
	}
	noPlan := []app.AgentToolDefinition{base[0], base[2]}
	withoutPlan := cloudDSHCheckpointDelegateToolCandidates(noPlan, nil)
	if len(withoutPlan) != 4 || strings.Contains(string(withoutPlan[0].Parameters), app.CloudDSHTaskWaitToolName) {
		t.Fatalf("child wait became recoverable without authorized plan support: candidates=%d", len(withoutPlan))
	}
	closed := cloudDSHCheckpointDelegateToolCandidates(base, []app.AgentToolDefinition{cloudDSHDelegateToolWithPlanSelectors(base)})
	if len(closed) != 4 {
		t.Fatalf("child wait checkpoint was allowed despite the current delegate gate being closed: candidates=%d", len(closed))
	}
}
