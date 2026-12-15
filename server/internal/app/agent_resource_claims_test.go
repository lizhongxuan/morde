package app

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"morde/server/internal/domain/task"
)

func TestAgentToolResourceClaimsConflictByAuthorizedResource(t *testing.T) {
	pathA := sha256.Sum256([]byte("src/a.go"))
	pathB := sha256.Sum256([]byte("src/b.go"))
	tests := []struct {
		name         string
		left         AgentToolResourceClaim
		right        AgentToolResourceClaim
		wantConflict bool
	}{
		{name: "same workspace file", left: AgentToolResourceClaim{Kind: "workspace_path", ResourceID: "w1234567", SubresourceSHA256: hex.EncodeToString(pathA[:])},
			right: AgentToolResourceClaim{Kind: "workspace_path", ResourceID: "w1234567", SubresourceSHA256: hex.EncodeToString(pathA[:])}, wantConflict: true},
		{name: "different workspace files", left: AgentToolResourceClaim{Kind: "workspace_path", ResourceID: "w1234567", SubresourceSHA256: hex.EncodeToString(pathA[:])},
			right: AgentToolResourceClaim{Kind: "workspace_path", ResourceID: "w1234567", SubresourceSHA256: hex.EncodeToString(pathB[:])}},
		{name: "workspace shell overlaps file", left: AgentToolResourceClaim{Kind: "workspace", ResourceID: "w1234567"},
			right: AgentToolResourceClaim{Kind: "workspace_path", ResourceID: "w1234567", SubresourceSHA256: hex.EncodeToString(pathA[:])}, wantConflict: true},
		{name: "different workspaces", left: AgentToolResourceClaim{Kind: "workspace", ResourceID: "w1234567"},
			right: AgentToolResourceClaim{Kind: "workspace_path", ResourceID: "w7654321", SubresourceSHA256: hex.EncodeToString(pathA[:])}},
		{name: "task wide overlaps all", left: AgentToolResourceClaim{Kind: "task", ResourceID: "q1234567"},
			right: AgentToolResourceClaim{Kind: "device", ResourceID: "i1234567"}, wantConflict: true},
		{name: "same connector", left: AgentToolResourceClaim{Kind: "connector", ResourceID: "k1234567"},
			right: AgentToolResourceClaim{Kind: "connector", ResourceID: "k1234567"}, wantConflict: true},
		{name: "separate device targets", left: AgentToolResourceClaim{Kind: "device", ResourceID: "i1234567"},
			right: AgentToolResourceClaim{Kind: "device", ResourceID: "i7654321"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := AgentToolResourceClaimsConflict(test.left, test.right); got != test.wantConflict {
				t.Fatalf("conflict=%t, want %t", got, test.wantConflict)
			}
		})
	}
}

func TestAgentToolDefinitionResourceClaimsAreDerivedAndBounded(t *testing.T) {
	value := task.Task{ID: "q1234567", WorkspaceID: "w1234567", HostID: "h1234567"}
	write := AgentToolDefinition{ModelTool: ModelTool{Name: "morde_workspace_write"}, WriteScope: AgentToolWriteScopeWorkspaceFile}
	claims, err := AgentToolDefinitionResourceClaims(value, write, []byte(`{"path":"src/./main.go","operations":[{"path":"src/main.go"},{"path":"README.md"}]}`))
	if err != nil || len(claims) != 2 || claims[0].SubresourceSHA256 == "" || claims[1].SubresourceSHA256 == "" {
		t.Fatalf("claims=%+v err=%v; want two canonical path claims", claims, err)
	}
	if claims[0].SubresourceSHA256 == claims[1].SubresourceSHA256 {
		t.Fatalf("different file paths unexpectedly share a claim: %+v", claims)
	}

	readOnly, err := AgentToolDefinitionResourceClaims(value, AgentToolDefinition{WriteScope: AgentToolWriteScopeReadOnly}, nil)
	if err != nil || readOnly == nil || len(readOnly) != 0 {
		t.Fatalf("read-only claims=%+v err=%v; want explicit empty claims", readOnly, err)
	}
	unknown, err := AgentToolDefinitionResourceClaims(value, AgentToolDefinition{}, nil)
	if err != nil || len(unknown) != 1 || unknown[0].Kind != "task" {
		t.Fatalf("unknown claims=%+v err=%v; want Task-wide fail-closed scope", unknown, err)
	}
	connector, err := AgentToolDefinitionResourceClaims(value, AgentToolDefinition{MCPConnectorID: "k1234567",
		WriteScope: AgentToolWriteScopeReadOnly}, nil)
	if err != nil || len(connector) != 0 {
		t.Fatalf("explicit MCP read-only claims=%+v err=%v", connector, err)
	}
	connector, err = AgentToolDefinitionResourceClaims(value, AgentToolDefinition{MCPConnectorID: "k1234567"}, nil)
	if err != nil || len(connector) != 1 || connector[0].Kind != "connector" {
		t.Fatalf("MCP connector claims=%+v err=%v", connector, err)
	}

	traversal, err := AgentToolDefinitionResourceClaims(value, write, []byte(`{"path":"../outside.txt"}`))
	if err != nil || len(traversal) != 1 || traversal[0].Kind != "task" {
		t.Fatalf("invalid path claims=%+v err=%v; want conservative Task scope", traversal, err)
	}
}
