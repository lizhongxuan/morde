package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
	"morde/server/internal/domain/workspace"
)

// This connector is entirely in memory. Its endpoint is never contacted and
// the response is synthetic; the Broker and its Store are the real ones.
type sharedProjectBrokerMCPClient struct {
	discoveries int
	calls       int
}

// Isolate the ordinary running-step approval response from MCP's additional
// approval hash. The pending gate is created by the real CommitTaskProgress;
// no approval decision or operation is inserted directly into the database.
func TestSharedProjectRunningStepApprovalResponse(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	f := newSharedProjectMCPFixtureWithCatalog(t, false)
	current := f.current
	if current.CurrentRevision == nil || current.InitiatorID == current.WorkspaceOwnerID {
		t.Fatal("expected a running shared Workspace task with a current revision")
	}
	stepID := mustID(t, domain.NewStepID)
	requestID := mustID(t, domain.NewPendingRequestID)
	const callID, toolName = "shared-approval-call", "shell.exec"
	requestHash := hashBytes("synthetic exact approval")
	revision := *current.CurrentRevision
	request := &task.PendingRequest{ID: requestID, TaskID: current.ID, Version: 1, WaitScope: task.WaitScopeStep,
		BlockedStepID: stepID, OperationKey: app.AgentOperationKey(callID), TaskRevision: &revision, Kind: "approval",
		Title: "Approve synthetic action", Object: "synthetic", Content: "Approve the synthetic action",
		Impact: "No external system is called.", CallID: callID, ToolName: toolName, RequestHash: requestHash,
		RuntimeGeneration: 1, RuntimeInstanceID: "synthetic-runtime", Status: task.PendingRequestPending}
	step := task.Step{ID: stepID, TaskID: current.ID, Sequence: 1, Kind: "tool", Status: task.StepWaitingUser,
		Title: "Approve synthetic action", Summary: request.Content, TaskRevision: &revision}
	payload, err := json.Marshal(map[string]any{"step_id": step.ID, "sequence": step.Sequence, "kind": step.Kind,
		"status": step.Status, "title": step.Title, "summary": step.Summary, "usage_tool_calls": current.Usage.ToolCalls,
		"usage_active_seconds": current.Usage.ActiveSeconds, "usage_model_tokens_known": false,
		"detail": map[string]any{"pending_id": request.ID, "pending_version": request.Version, "call_id": callID}})
	if err != nil {
		t.Fatal(err)
	}
	progress := app.TaskProgress{TaskID: current.ID, LeaseOwner: current.Lease.Owner, LeaseVersion: current.Lease.Version,
		Status: task.StatusRunning, CurrentStep: stepID, Usage: current.Usage, Steps: []task.Step{step},
		Event: task.Event{TaskID: current.ID, Type: "task.step", Payload: payload}, PendingRequest: request,
		ToolCall: &app.TaskToolCallProgress{AgentSessionID: current.AgentSessionID, AgentInstanceID: current.AgentInstanceID,
			AgentGeneration: current.AgentGeneration, AuthorizationVersion: current.Authorization.Version,
			TaskRevision: revision, CallKey: callID, ToolName: toolName, RequestDigest: requestHash,
			Phase: "prepare", DetailState: "not_recorded"}}
	if _, err := f.project.store.CommitTaskProgress(ctx, progress); err != nil {
		t.Fatalf("create running approval gate: %v", err)
	}
	response := testIdempotency(current.InitiatorID, "task.pending.respond", "shared-step-approval")
	response.ResourceID, response.RelatedID = current.ID, requestID
	if err := f.project.store.RespondToPendingRequest(ctx, response, current.ID, requestID, 1, task.PendingDecisionApprove); err != nil {
		t.Fatalf("respond to shared Workspace approval: %v", err)
	}
}

func (c *sharedProjectBrokerMCPClient) ListTools(context.Context, string, http.Header) ([]app.MCPConnectorToolDefinition, error) {
	c.discoveries++
	return []app.MCPConnectorToolDefinition{{Name: "issue_read", Description: "Read a synthetic issue",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"owner":{"type":"string"},"repo":{"type":"string"},"method":{"type":"string"},"issue_number":{"type":"integer"}},"required":["owner","repo","method","issue_number"],"additionalProperties":false}`)}}, nil
}

func (c *sharedProjectBrokerMCPClient) CallTool(_ context.Context, _ string, _ http.Header, name string,
	arguments json.RawMessage) (app.MCPConnectorToolResult, error) {
	c.calls++
	var input struct {
		Owner       string `json:"owner"`
		Repo        string `json:"repo"`
		Method      string `json:"method"`
		IssueNumber int    `json:"issue_number"`
	}
	if name != "issue_read" || json.Unmarshal(arguments, &input) != nil || input.Owner != "acme" ||
		input.Repo != "demo" || input.Method != "get" || input.IssueNumber != 42 {
		return app.MCPConnectorToolResult{}, fmt.Errorf("unexpected synthetic MCP call")
	}
	return app.MCPConnectorToolResult{Text: []string{"synthetic issue response"}}, nil
}

// Inject a stale/corrupt owner only at the Broker's binding read boundary; all
// other operations still use the real PostgreSQL Store and project grants.
type sharedProjectBrokerWrongBindingOwner struct {
	*Store
	wrongOwner string
}

func (s *sharedProjectBrokerWrongBindingOwner) GetWorkspaceBinding(ctx context.Context, hostID, workspaceID string) (workspace.Binding, error) {
	binding, err := s.Store.GetWorkspaceBinding(ctx, hostID, workspaceID)
	if err == nil {
		binding.OwnerID = s.wrongOwner
	}
	return binding, err
}

func TestSharedProjectMCPBrokerFirstCallWithRealApproval(t *testing.T) {
	for _, scenario := range []string{"authorized", "revoked", "wrong binding owner"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			f := newSharedProjectMCPFixtureWithCatalog(t, false)
			if f.current.InitiatorID == f.workspace.OwnerID || f.current.WorkspaceOwnerID != f.workspace.OwnerID {
				t.Fatal("fixture must use an independently granted shared Workspace")
			}
			client := &sharedProjectBrokerMCPClient{}
			broker, err := app.NewCloudDSHToolBroker(f.project.store, &app.RuntimeToolExecutor{}, m09PostgresMCPCredentials{}, client)
			if err != nil {
				t.Fatal(err)
			}
			discoverArgs, err := json.Marshal(map[string]string{"connector_id": f.grant.ConnectorID})
			if err != nil {
				t.Fatal(err)
			}
			discover := app.ModelToolCall{CallID: "shared-broker-discover", Name: "mcp_discover",
				Arguments: string(discoverArgs), TaskFence: m09TaskFence(f.selected)}
			if result, err := broker.Execute(ctx, f.selected.task, discover); err != nil || result.Status != app.AgentToolSucceeded || client.discoveries != 1 {
				t.Fatalf("discover through Broker and Store: result=%+v err=%v discoveries=%d", result, err, client.discoveries)
			}
			callArgs, err := json.Marshal(map[string]any{"connector_id": f.grant.ConnectorID, "tool_name": "issue_read",
				"arguments": map[string]any{"owner": "acme", "repo": "demo", "method": "get", "issue_number": 42}})
			if err != nil {
				t.Fatal(err)
			}
			call := app.ModelToolCall{CallID: "shared-broker-first-call", Name: "mcp_call",
				Arguments: string(callArgs), TaskFence: m09TaskFence(f.selected)}
			if result, err := broker.Execute(ctx, f.selected.task, call); err != nil || result.Status != app.AgentToolNeedsUser || client.calls != 0 {
				t.Fatalf("request exact MCP approval: result=%+v err=%v calls=%d", result, err, client.calls)
			}
			details, err := f.project.store.GetTask(ctx, f.current.ID, f.current.InitiatorID)
			if err != nil || details.PendingRequest == nil || details.PendingRequest.Status != task.PendingRequestPending {
				t.Fatalf("read pending approval: pending=%+v err=%v", details.PendingRequest, err)
			}
			pending := details.PendingRequest
			response := testIdempotency(f.current.InitiatorID, "task.pending.respond", "shared-broker-approve")
			response.ResourceID, response.RelatedID = f.current.ID, pending.ID
			if err := f.project.store.RespondToPendingRequest(ctx, response, f.current.ID, pending.ID, pending.Version, task.PendingDecisionApprove); err != nil {
				t.Fatalf("approve exact shared Workspace MCP call: %v", err)
			}
			if scenario == "revoked" {
				if err := f.project.store.RevokeHostMember(ctx, f.host.ID, f.project.owner.UserID, f.project.member.UserID); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "wrong binding owner" {
				broker, err = app.NewCloudDSHToolBroker(&sharedProjectBrokerWrongBindingOwner{Store: f.project.store,
					wrongOwner: f.current.InitiatorID}, &app.RuntimeToolExecutor{}, m09PostgresMCPCredentials{}, client)
				if err != nil {
					t.Fatal(err)
				}
			}
			result, executeErr := broker.Execute(ctx, f.selected.task, call)
			if scenario != "authorized" {
				if executeErr == nil && result.Status == app.AgentToolSucceeded || client.calls != 0 {
					t.Fatalf("%s dispatched the synthetic connector: result=%+v err=%v calls=%d", scenario, result, executeErr, client.calls)
				}
				var dispatched int
				if err := f.project.store.pool.QueryRow(ctx, `SELECT count(*) FROM task_mcp_connector_operations
WHERE task_id=$1 AND call_id=$2 AND status IN ('dispatched','succeeded')`, f.current.ID, call.CallID).Scan(&dispatched); err != nil || dispatched != 0 {
					t.Fatalf("%s persisted dispatched ledger entries=%d err=%v", scenario, dispatched, err)
				}
				return
			}
			if executeErr != nil || result.Status != app.AgentToolSucceeded || client.calls != 1 || !strings.Contains(result.Output, "synthetic issue response") {
				t.Fatalf("execute authorized shared MCP call: result=%+v err=%v calls=%d", result, executeErr, client.calls)
			}
			var status, approvalID, hostID, workspaceID string
			var approvalVersion, bindingVersion int64
			if err := f.project.store.pool.QueryRow(ctx, `SELECT status,approval_id,approval_version,host_id,workspace_id,binding_version
FROM task_mcp_connector_operations WHERE task_id=$1 AND call_id=$2`, f.current.ID, call.CallID).
				Scan(&status, &approvalID, &approvalVersion, &hostID, &workspaceID, &bindingVersion); err != nil {
				t.Fatal(err)
			}
			if status != string(task.OperationSucceeded) || approvalID != pending.ID || approvalVersion <= 0 ||
				hostID != f.host.ID || workspaceID != f.workspace.ID || bindingVersion != f.binding.BindingVersion {
				t.Fatalf("unexpected MCP ledger binding: status=%s approval=%s/%d host=%s workspace=%s binding=%d",
					status, approvalID, approvalVersion, hostID, workspaceID, bindingVersion)
			}
		})
	}
}
