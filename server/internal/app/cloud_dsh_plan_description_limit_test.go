package app

import (
	"bytes"
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"morde/server/internal/domain/task"
)

func TestPlanToolDescriptionsStayWithinWorkerLimitWithoutChangingSchema(t *testing.T) {
	operationSuffix := " Include morde_plan_step_id for the current plan step that owns this operation and copy morde_plan_revision exactly from the current plan."
	readSuffix := " Include morde_plan_step_id for the current persisted plan step that owns this read and copy morde_plan_revision exactly from the current plan."
	commandSuffix := " Include morde_plan_step_id for the current persisted plan step that owns this command and copy morde_plan_revision exactly from the current plan."
	for _, item := range []struct {
		name, tool, suffix string
		add                func([]AgentToolDefinition, int64, ...bool) ([]AgentToolDefinition, error)
	}{
		{"host", runtimeToolFileRead, operationSuffix, addPlanStepArgumentToHostTools},
		{"MCP", cloudDSHMCPCallToolName, operationSuffix, addPlanStepArgumentToMCPTools},
		{"skill read", cloudDSHSkillReadToolName, readSuffix, addPlanStepArgumentToDirectReadTools},
		{"hub", hubTaskToolName("morde_hub_command", "i7654321", 5), commandSuffix, addPlanStepArgumentToHubOperationTools},
	} {
		t.Run(item.name, func(t *testing.T) {
			makeDefinition := func(description string) AgentToolDefinition {
				return AgentToolDefinition{ModelTool: ModelTool{Name: item.tool, Description: description,
					Parameters: json.RawMessage(`{"type":"object","properties":{},"required":[],"additionalProperties":false}`)}}
			}
			exactBase := strings.Repeat("x", 2048-len(item.suffix))
			exact, err := item.add([]AgentToolDefinition{makeDefinition(exactBase)}, 9)
			if err != nil || exact[0].Description != exactBase+item.suffix {
				t.Fatalf("previously valid description changed: err=%v", err)
			}
			longBase := exactBase + "x"
			long, err := item.add([]AgentToolDefinition{makeDefinition(longBase)}, 9)
			if err != nil || long[0].Description != longBase || len(long[0].Description) > 2048 {
				t.Fatalf("oversized suffix was retained: err=%v", err)
			}
			if !bytes.Equal(exact[0].Parameters, long[0].Parameters) ||
				!bytes.Contains(long[0].Parameters, []byte(cloudDSHPlanStepIDArgumentName)) ||
				!bytes.Contains(long[0].Parameters, []byte(cloudDSHPlanRevisionArgumentName)) {
				t.Fatal("plan selectors or schema changed at the description boundary")
			}
		})
	}
}

func TestStrictDAGToolSelectorsStayOptionalAndStableAcrossPlanRevisions(t *testing.T) {
	for _, item := range []struct {
		name, tool string
		add        func([]AgentToolDefinition, int64, ...bool) ([]AgentToolDefinition, error)
	}{
		{"host", runtimeToolFileRead, addPlanStepArgumentToHostTools},
		{"MCP", cloudDSHMCPCallToolName, addPlanStepArgumentToMCPTools},
		{"read", cloudDSHSkillReadToolName, addPlanStepArgumentToDirectReadTools},
		{"hub", hubTaskToolName("morde_hub_command", "i7654321", 5), addPlanStepArgumentToHubOperationTools},
	} {
		t.Run(item.name, func(t *testing.T) {
			var original AgentToolDefinition
			for _, revision := range []int64{0, 1, 7} {
				definition := AgentToolDefinition{ModelTool: ModelTool{Name: item.tool, Description: "Authorized tool.",
					Parameters: json.RawMessage(`{"type":"object","properties":{},"required":[],"additionalProperties":false}`)}}
				got, err := item.add([]AgentToolDefinition{definition}, revision, true)
				if err != nil || len(got) != 1 {
					t.Fatalf("revision %d: %v", revision, err)
				}
				if revision == 0 {
					original = got[0]
				} else if !bytes.Equal(original.Parameters, got[0].Parameters) || original.Description != got[0].Description {
					t.Fatal("strict DAG catalog changed when the plan revision changed")
				}
				var schema struct {
					Properties map[string]json.RawMessage `json:"properties"`
					Required   []string                   `json:"required"`
				}
				if err := json.Unmarshal(got[0].Parameters, &schema); err != nil {
					t.Fatal(err)
				}
				var revisionSchema struct {
					Minimum int64   `json:"minimum"`
					Enum    []int64 `json:"enum"`
				}
				if len(schema.Properties[cloudDSHPlanStepIDArgumentName]) == 0 ||
					json.Unmarshal(schema.Properties[cloudDSHPlanRevisionArgumentName], &revisionSchema) != nil ||
					revisionSchema.Minimum != 1 || len(revisionSchema.Enum) != 0 ||
					containsString(schema.Required, cloudDSHPlanStepIDArgumentName) ||
					containsString(schema.Required, cloudDSHPlanRevisionArgumentName) {
					t.Fatalf("unstable or required selector schema: %s", got[0].Parameters)
				}
			}
		})
	}
}

type strictPlanWithoutSettlementStore struct{ *cloudDSHBrokerTaskStore }

func (s *strictPlanWithoutSettlementStore) ReadTaskPlanDAGContract(context.Context, task.Task) (int16, error) {
	return 1, nil
}

func TestStrictDAGToolCatalogRemainsPinnedWhenPlanChanges(t *testing.T) {
	base, broker, current := newBriefPlanBroker(t)
	broker.store = &planNodeSettlementTestStore{cloudDSHBrokerTaskStore: base}
	before, err := broker.Definitions(context.Background(), current)
	if err != nil {
		t.Fatal(err)
	}
	byName := func(definitions []AgentToolDefinition) map[string]AgentToolDefinition {
		result := make(map[string]AgentToolDefinition, len(definitions))
		for _, definition := range definitions {
			result[definition.Name] = definition
		}
		return result
	}
	initial := byName(before)
	if _, ok := initial[cloudDSHTaskPlanStepCompleteToolName]; !ok {
		t.Fatal("strict DAG catalog did not expose step completion before plan creation")
	}
	for _, revision := range []int64{1, 2} {
		base.details.Plan = &task.Plan{Revision: revision}
		after, err := broker.Definitions(context.Background(), current)
		if err != nil {
			t.Fatalf("revision %d: %v", revision, err)
		}
		if !reflect.DeepEqual(initial, byName(after)) {
			t.Fatalf("strict DAG catalog changed after plan revision %d", revision)
		}
	}
}

func TestStrictDAGCatalogFailsClosedWithoutSettlement(t *testing.T) {
	base, broker, current := newBriefPlanBroker(t)
	broker.store = &strictPlanWithoutSettlementStore{cloudDSHBrokerTaskStore: base}
	if _, err := broker.Definitions(context.Background(), current); err == nil {
		t.Fatal("strict DAG catalog was exposed without its settlement store")
	}
}
