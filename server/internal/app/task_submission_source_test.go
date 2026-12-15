package app

import (
	"crypto/sha256"
	"testing"

	"morde/server/internal/domain/eventtrigger"
	"morde/server/internal/domain/task"
)

func taskSubmissionSourceForToolTest(t *testing.T, value task.Task, tools, resources []string) TaskSubmissionSource {
	t.Helper()
	permissionHash, err := hashIdempotencyRequest(struct {
		ConversationID string   `json:"conversation_id"`
		HostID         string   `json:"host_id"`
		ModelID        string   `json:"model_id"`
		AllowedTools   []string `json:"allowed_tools"`
		ResourceIDs    []string `json:"resource_ids"`
	}{value.ConversationID, value.HostID, value.ModelID, tools, resources})
	if err != nil {
		t.Fatal(err)
	}
	payloadHash := sha256.Sum256([]byte("event payload"))
	requestHash := sha256.Sum256([]byte("canonical request"))
	return TaskSubmissionSource{
		OwnerID: value.OwnerID, Kind: EventTriggerTaskSubmissionSource, SourceID: "e1234567", ReceiptID: "o1234567",
		SourceRevision: 2, SecretVersion: 1, Protocol: eventtrigger.WebhookProtocolGeneric,
		EventType: "build.completed", PayloadSHA256: payloadHash[:], RequestSHA256: requestHash[:],
		PermissionSHA256: permissionHash, TargetConversationID: value.ConversationID, TargetHostID: value.HostID,
		TargetModelID: value.ModelID, AllowedTools: tools, ResourceIDs: resources,
	}
}

func taskSubmissionSourceToolTestTask() task.Task {
	return task.Task{ID: "q1234567", OwnerID: "u1234567", InitiatorID: "u1234567", ConversationID: "c1234567",
		ModelID: "model-test", HostID: "h1234567", WorkspaceID: "w1234567"}
}

func TestTaskSubmissionSourceToolAuthorizationIsAnExactCeiling(t *testing.T) {
	value := taskSubmissionSourceToolTestTask()
	tests := []struct {
		name      string
		tools     []string
		resources []string
		call      ModelToolCall
		wantError bool
	}{
		{name: "listed workspace tool and bound resource", tools: []string{cloudDSHWorkspaceReadToolName},
			resources: []string{"workspace:w1234567"}, call: ModelToolCall{Name: cloudDSHWorkspaceReadToolName, Arguments: `{"path":"README.md"}`}},
		{name: "empty tool list denies every tool", resources: []string{"workspace:w1234567"},
			call: ModelToolCall{Name: cloudDSHWorkspaceReadToolName, Arguments: `{"path":"README.md"}`}, wantError: true},
		{name: "empty resource list denies a Host tool", tools: []string{runtimeToolShellExec},
			call: ModelToolCall{Name: runtimeToolShellExec, Arguments: `{"command":"pwd"}`}, wantError: true},
		{name: "different Workspace cannot widen the Task target", tools: []string{cloudDSHWorkspaceReadToolName},
			resources: []string{"workspace:w8765432"}, call: ModelToolCall{Name: cloudDSHWorkspaceReadToolName,
				Arguments: `{"workspace_id":"w8765432","path":"README.md"}`}, wantError: true},
		{name: "unknown resource identifier fails closed", tools: []string{cloudDSHWebSearchToolName},
			call: ModelToolCall{Name: cloudDSHWebSearchToolName, Arguments: `{"query":"build","private_record_id":"x"}`}, wantError: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			source := taskSubmissionSourceForToolTest(t, value, test.tools, test.resources)
			err := source.AuthorizeToolCall(value, test.call)
			if (err != nil) != test.wantError {
				t.Fatalf("AuthorizeToolCall() error = %v, wantError %t", err, test.wantError)
			}
		})
	}
}

func TestCloudDSHDefinitionsApplyTaskSubmissionSourceToolCeiling(t *testing.T) {
	value := taskSubmissionSourceToolTestTask()
	source := taskSubmissionSourceForToolTest(t, value, []string{cloudDSHWebSearchToolName, cloudDSHWorkspaceReadToolName}, nil)
	store := &cloudDSHBrokerTaskStore{
		runtimeToolTaskStore: &runtimeToolTaskStore{details: TaskDetails{Task: value}},
		taskSubmissionSource: &source,
	}
	broker := &CloudDSHToolBroker{store: store}
	definitions, err := broker.applyTaskSubmissionSourceToolCeiling(t.Context(), value, []AgentToolDefinition{
		{ModelTool: ModelTool{Name: cloudDSHWebSearchToolName}},
		{ModelTool: ModelTool{Name: cloudDSHWorkspaceReadToolName}},
		{ModelTool: ModelTool{Name: agentAskUserQuestionToolName}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(definitions) != 1 || definitions[0].Name != cloudDSHWebSearchToolName {
		t.Fatalf("source-filtered definitions = %#v; want only explicitly listed tool", definitions)
	}
	source.ResourceIDs = []string{"workspace:w1234567"}
	source.PermissionSHA256 = taskSubmissionSourcePermissionHashForTest(t, source)
	store.taskSubmissionSource = &source
	definitions, err = broker.applyTaskSubmissionSourceToolCeiling(t.Context(), value, []AgentToolDefinition{
		{ModelTool: ModelTool{Name: cloudDSHWebSearchToolName}},
		{ModelTool: ModelTool{Name: cloudDSHWorkspaceReadToolName}},
		{ModelTool: ModelTool{Name: agentAskUserQuestionToolName}},
	})
	if err != nil || len(definitions) != 2 || definitions[0].Name != cloudDSHWebSearchToolName ||
		definitions[1].Name != cloudDSHWorkspaceReadToolName {
		t.Fatalf("resource-authorized source definitions = %#v, err=%v", definitions, err)
	}
}

func taskSubmissionSourcePermissionHashForTest(t *testing.T, source TaskSubmissionSource) []byte {
	t.Helper()
	digest, err := hashIdempotencyRequest(struct {
		ConversationID string   `json:"conversation_id"`
		HostID         string   `json:"host_id"`
		ModelID        string   `json:"model_id"`
		AllowedTools   []string `json:"allowed_tools"`
		ResourceIDs    []string `json:"resource_ids"`
	}{source.TargetConversationID, source.TargetHostID, source.TargetModelID, source.AllowedTools, source.ResourceIDs})
	if err != nil {
		t.Fatal(err)
	}
	return digest
}
