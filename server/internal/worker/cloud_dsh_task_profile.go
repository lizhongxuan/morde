package worker

import (
	"errors"

	"morde/server/internal/app"
	"morde/server/internal/domain/task"
)

var errCloudDSHWebResearchToolUnavailable = errors.New("required web research tool is unavailable")

const (
	cloudDSHWebResearchSearchToolName      = "morde_web_search"
	cloudDSHWebResearchReadToolName        = "morde_web_read"
	cloudDSHWebResearchParallelMaxChildren = 3
)

// The start frame carries a model capability/Task budget ceiling, not the
// provider request allocation. ModelGateway fits the actual request and quota.
func cloudDSHTaskLegacyModelOutputTokens(value task.Task, contextWindow, modelOutput int) int64 {
	capacity := modelOutput
	if capacity <= 0 {
		capacity = app.DefaultUnverifiedModelOutputTokens
	}
	if contextWindow > 1 {
		capacity = min(capacity, contextWindow-1)
	}
	return min(int64(capacity), value.Budget.ModelTokens)
}

// cloudDSHTaskProfileToolDefinitions applies the Task's least-privilege tool
// profile only to its first revision. The returned child policy must be used
// to decide whether delegation and background child Agents are exposed.
func cloudDSHTaskProfileToolDefinitions(value task.Task, definitions []app.AgentToolDefinition) ([]app.AgentToolDefinition, bool, error) {
	unchanged := append([]app.AgentToolDefinition(nil), definitions...)
	context := value.ConversationContext
	if context == nil {
		return unchanged, true, nil
	}
	if !context.AgentToolProfile.Valid() {
		return nil, false, errors.New("invalid Task Agent tool profile")
	}
	if !initialCloudDSHTaskRevision(value) || context.AgentToolProfile == "" {
		return unchanged, true, nil
	}
	if !context.AgentToolProfile.IsWebResearch() {
		return unchanged, true, nil
	}

	filtered := make([]app.AgentToolDefinition, 0, 3)
	hasSearch, hasRead := false, false
	for _, definition := range definitions {
		switch definition.Name {
		case cloudDSHWebResearchSearchToolName:
			filtered = append(filtered, definition)
			hasSearch = true
		case cloudDSHWebResearchReadToolName:
			filtered = append(filtered, definition)
			hasRead = true
		default:
			if app.IsCloudDSHClarificationToolName(definition.Name) {
				filtered = append(filtered, definition)
			}
		}
	}
	if !hasSearch || !hasRead {
		return nil, false, errCloudDSHWebResearchToolUnavailable
	}
	return filtered, context.AgentToolProfile == task.AgentToolProfileWebResearchParallel, nil
}

// cloudDSHTaskProfileToolDefinitionsForBinding projects the definitions of
// any revision down to the capabilities its Harness binding authorizes.
// Unlike the initial web-research profile above, this applies at every
// revision: a later revision that turned read-only must not keep showing
// write tools. A pending or superseded binding is not settled yet, so the
// definitions are left unchanged. The delegation policy is untouched.
func cloudDSHTaskProfileToolDefinitionsForBinding(value task.Task, definitions []app.AgentToolDefinition, binding app.HarnessBindingResolution) ([]app.AgentToolDefinition, bool, error) {
	if err := binding.Validate(); err != nil {
		return nil, false, err
	}
	if binding.Binding.State != app.HarnessBindingStateBound && binding.Binding.State != app.HarnessBindingStateBlocked {
		return append([]app.AgentToolDefinition(nil), definitions...), true, nil
	}
	catalog, err := app.BuildAuthorizedCatalog(definitions, binding)
	if err != nil {
		return nil, false, err
	}
	return catalog.Definitions, true, nil
}
func initialCloudDSHTaskRevision(value task.Task) bool {
	return value.CurrentRevision == nil || *value.CurrentRevision == 0
}

func cloudDSHTaskProfileSkipsInitialPersonalContext(value task.Task) bool {
	return value.ConversationContext != nil && initialCloudDSHTaskRevision(value) &&
		value.ConversationContext.Scope == "personal" &&
		value.ConversationContext.AgentToolProfile.IsWebResearch()
}
