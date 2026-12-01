package app

import (
	"context"
	"encoding/json"
	"testing"

	"morde/server/internal/domain/task"
	"morde/server/internal/domain/workspace"
)

func TestCloudDSHMCPBrokerUsesSharedWorkspaceOwner(t *testing.T) {
	for _, tc := range []struct {
		name, bindingOwner, bindingHost, bindingWorkspace string
		wantCall                                          bool
	}{
		{name: "authorized shared member", bindingOwner: "u1234567", bindingHost: "h1234567", bindingWorkspace: "w1234567", wantCall: true},
		{name: "initiator is not the workspace owner", bindingOwner: "u7654321", bindingHost: "h1234567", bindingWorkspace: "w1234567"},
		{name: "different host", bindingOwner: "u1234567", bindingHost: "h7654321", bindingWorkspace: "w1234567"},
		{name: "different workspace", bindingOwner: "u1234567", bindingHost: "h1234567", bindingWorkspace: "w7654321"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newRuntimeToolExecutorFixture(t, nil)
			current := &fixture.store.details.Task
			current.ProjectID, current.InitiatorID, current.WorkspaceOwnerID = "j1234567", "u7654321", "u1234567"
			current.ExecutionLocation = "server"
			version := int64(4)
			current.WorkspaceProjectResourceVersion = &version
			connectorID := "k1234567"
			store := &cloudDSHMCPStoreStub{
				cloudDSHBrokerTaskStore: &cloudDSHBrokerTaskStore{runtimeToolTaskStore: fixture.store},
				mcpConnectorStoreStub: &mcpConnectorStoreStub{values: map[string]MCPConnectorRecord{
					connectorID: {ID: connectorID, OwnerID: current.OwnerID, EndpointURL: "https://mcp.example.test", Enabled: true, Revision: 1},
				}},
				grants: []TaskMCPConnectorGrant{{TaskID: current.ID, OwnerID: current.OwnerID, ConnectorOwnerID: current.OwnerID,
					ProjectID: current.ProjectID, ProjectGrantVersion: 4, ConnectorID: connectorID, ConnectorRevision: 1, GrantVersion: 1}},
				binding: &workspace.Binding{OwnerID: tc.bindingOwner, HostID: tc.bindingHost,
					Workspace: workspace.Workspace{ID: tc.bindingWorkspace}, BindingVersion: 9},
				projectGrantActive: true, projectGrantVersion: 4,
			}
			fixture.executor.store = store
			client := &cloudDSHMCPClientStub{tools: []MCPConnectorToolDefinition{{Name: "lookup", InputSchema: json.RawMessage(`{"type":"object"}`)}},
				result: MCPConnectorToolResult{Text: []string{"synthetic result"}}}
			broker, err := NewCloudDSHToolBroker(store, fixture.executor, cloudDSHMCPCredentialStub{}, client)
			if err != nil {
				t.Fatal(err)
			}
			claimed := store.details.Task
			discoverSelectedMCPForTest(t, broker, claimed, connectorID)
			call := selectedMCPCallForTest(t, "shared-project-mcp", connectorID, "lookup", `{}`)
			pending, err := broker.Execute(context.Background(), claimed, call)
			if err != nil || pending.Status != AgentToolNeedsUser || client.callCalls != 0 {
				t.Fatalf("expected exact approval before shared MCP call: %+v, %v", pending, err)
			}
			resumeCloudDSHMCPApproval(t, store, task.PendingDecisionApprove)
			result, err := broker.Execute(context.Background(), store.details.Task, call)
			if tc.wantCall {
				if err != nil || result.Status != AgentToolSucceeded || client.callCalls != 1 || len(store.operations) != 1 {
					t.Fatalf("authorized shared Workspace call = %+v, %v, calls=%d operations=%d", result, err, client.callCalls, len(store.operations))
				}
			} else if client.callCalls != 0 || len(store.operations) != 0 {
				t.Fatalf("incorrect Workspace binding reached connector: %+v, %v, calls=%d", result, err, client.callCalls)
			}
		})
	}
}
