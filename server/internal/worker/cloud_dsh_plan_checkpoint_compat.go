package worker

import (
	"bytes"
	"encoding/json"
	"strings"

	"morde/server/internal/app"
)

// A Task may create its first plan after its tool catalog is checkpointed.
// On recovery, reconstruct only the exact pre-plan form of a currently
// authorized tool whose selectors match the server-generated schema. Calls
// made after restore still pass the Broker's current plan/permission checks.
func cloudDSHPrePlanToolCandidates(current app.AgentToolDefinition) []app.AgentToolDefinition {
	var schema map[string]json.RawMessage
	if json.Unmarshal(current.Parameters, &schema) != nil || schema == nil {
		return nil
	}
	var properties map[string]json.RawMessage
	if json.Unmarshal(schema["properties"], &properties) != nil || properties == nil {
		return nil
	}
	var step struct {
		Type        string `json:"type"`
		Pattern     string `json:"pattern"`
		Description string `json:"description"`
	}
	var revision struct {
		Type        string  `json:"type"`
		Enum        []int64 `json:"enum"`
		Description string  `json:"description"`
	}
	stepRaw, hasStep := properties["morde_plan_step_id"]
	revisionRaw, hasRevision := properties["morde_plan_revision"]
	if !hasStep || !hasRevision || json.Unmarshal(stepRaw, &step) != nil || json.Unmarshal(revisionRaw, &revision) != nil ||
		step.Type != "string" || step.Pattern != `^[A-Za-z0-9][A-Za-z0-9_-]{0,39}$` ||
		(step.Description != "ID of the current persisted plan step this operation performs." &&
			step.Description != "ID of the current persisted plan step this read supports.") ||
		revision.Type != "integer" || len(revision.Enum) != 1 || revision.Enum[0] < 1 ||
		revision.Description != "Current persisted plan revision; copy the provided value exactly." {
		return nil
	}
	// Reject lookalike selector objects with extra properties.
	for _, pair := range []struct {
		raw   json.RawMessage
		value any
	}{{stepRaw, step}, {revisionRaw, revision}} {
		encoded, err := json.Marshal(pair.value)
		if err != nil {
			return nil
		}
		left, okLeft := canonicalCloudDSHJSON(pair.raw)
		right, okRight := canonicalCloudDSHJSON(encoded)
		if !okLeft || !okRight || !bytes.Equal(left, right) {
			return nil
		}
	}
	var required []string
	if json.Unmarshal(schema["required"], &required) != nil {
		return nil
	}
	kept := make([]string, 0, len(required))
	stepCount, revisionCount := 0, 0
	for _, name := range required {
		switch name {
		case "morde_plan_step_id":
			stepCount++
		case "morde_plan_revision":
			revisionCount++
		default:
			kept = append(kept, name)
		}
	}
	if stepCount != 1 || revisionCount != 1 {
		return nil
	}
	delete(properties, "morde_plan_step_id")
	delete(properties, "morde_plan_revision")
	encodedProperties, err := json.Marshal(properties)
	if err != nil {
		return nil
	}
	schema["properties"] = encodedProperties
	description := current.Description
	for _, suffix := range []string{
		" Include morde_plan_step_id for the current plan step that owns this operation and copy morde_plan_revision exactly from the current plan.",
		" Include morde_plan_step_id for the current persisted plan step that owns this read and copy morde_plan_revision exactly from the current plan.",
		" Include morde_plan_step_id for the current persisted plan step that owns this command and copy morde_plan_revision exactly from the current plan.",
	} {
		if strings.HasSuffix(description, suffix) {
			description = strings.TrimSuffix(description, suffix)
			break
		}
	}
	variants := []json.RawMessage{}
	encodedRequired, _ := json.Marshal(kept)
	variants = append(variants, encodedRequired)
	if len(kept) == 0 {
		variants = append(variants, nil, json.RawMessage("null"))
	}
	result := make([]app.AgentToolDefinition, 0, len(variants))
	for _, requiredValue := range variants {
		if requiredValue == nil {
			delete(schema, "required")
		} else {
			schema["required"] = requiredValue
		}
		encoded, err := json.Marshal(schema)
		if err != nil {
			return nil
		}
		candidate := current
		candidate.Parameters, candidate.Description = encoded, description
		result = append(result, candidate)
	}
	return result
}
