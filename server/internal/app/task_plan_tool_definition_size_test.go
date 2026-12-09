package app

import "testing"

func TestTaskPlanToolDescriptionFitsRuntimeLimit(t *testing.T) {
	for _, definition := range []AgentToolDefinition{cloudDSHTaskPlanDefinition(), cloudDSHTaskPlanStepCompleteDefinition()} {
		if length := len(definition.Description); length == 0 || length > 2048 {
			t.Fatalf("%s description has %d bytes; DSH accepts at most 2048", definition.Name, length)
		}
	}
}
