package worker

import (
	"context"
	"encoding/json"
	"errors"
	"sort"

	"morde/server/internal/app"
	"morde/server/internal/domain/task"
)

const cloudDSHMaxHarnessBindingBytes = 64 << 10

func cloudDSHCurrentHarnessBinding(ctx context.Context, tools CloudDSHTools, value task.Task,
	definitions []app.AgentToolDefinition) (app.CloudDSHHarnessBinding, bool, error) {
	resolver, ok := tools.(app.CloudDSHHarnessBindingResolver)
	if !ok {
		// Test and scheduled-task tool adapters may not have a server Task store
		// from which to revalidate this projection. Production Broker adapters
		// implement the resolver and fail closed on missing current state.
		return app.CloudDSHHarnessBinding{}, false, nil
	}
	binding, err := resolver.ResolveHarnessBinding(ctx, value, definitions)
	if err != nil {
		return app.CloudDSHHarnessBinding{}, false, errors.New("dsh current Task binding is unavailable")
	}
	if binding.TaskID != value.ID || binding.OwnerID != value.OwnerID || binding.InitiatorID != value.InitiatorID ||
		binding.ProjectID != value.ProjectID || binding.ConversationID != value.ConversationID ||
		binding.TaskRevision != cloudDSHTaskRevision(value) || binding.AuthorizationVersion != value.Authorization.Version {
		return app.CloudDSHHarnessBinding{}, false, errors.New("dsh current Task binding does not match the claimed revision")
	}
	definitionNames := make([]string, 0, len(definitions))
	for _, definition := range definitions {
		definitionNames = append(definitionNames, definition.Name)
	}
	sort.Strings(definitionNames)
	if len(binding.Capabilities) != len(definitionNames) {
		return app.CloudDSHHarnessBinding{}, false, errors.New("dsh current Task binding capability catalog is incomplete")
	}
	for index, capability := range binding.Capabilities {
		if capability.Name != definitionNames[index] || (index > 0 && binding.Capabilities[index-1].Name >= capability.Name) {
			return app.CloudDSHHarnessBinding{}, false, errors.New("dsh current Task binding capability catalog changed")
		}
	}
	encoded, err := json.Marshal(binding)
	if err != nil || len(encoded) > cloudDSHMaxHarnessBindingBytes {
		return app.CloudDSHHarnessBinding{}, false, errors.New("dsh current Task binding exceeds its size limit")
	}
	return binding, true, nil
}
