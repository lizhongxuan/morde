package worker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
	storepostgres "morde/server/internal/store/postgres"
)

const toolEvidenceEndpointLatency = 12 * time.Millisecond

func TestCloudDSHToolEvidencePairsRealWorkerResults(t *testing.T) {
	provider := &searchDSHNewsAdapter{failSearch: true}
	adapter := loopbackToolEvidenceEndpoint(t, provider, false)
	var model *searchDSHNewsModel
	run := runSearchDSHWorkerTask(t, "Try the search, then read the known synthetic source "+searchDSHNewsURL,
		"worker-tool-evidence-pairs", "worker-tool-evidence", adapter, nil, nil, func(taskID string) CloudDSHModels {
			model = &searchDSHNewsModel{taskID: taskID, expectSearchFailure: true}
			return model
		})
	if calls, failedSearch, readPage := model.observation(); calls != 3 || !failedSearch || !readPage ||
		run.details.Task.Status != task.StatusCompleted || run.details.Task.Result != searchDSHNewsAnswer {
		t.Fatalf("fixed model did not receive both actual results: calls=%d failed search=%t read page=%t status=%s",
			calls, failedSearch, readPage, run.details.Task.Status)
	}
	store := run.store.(*storepostgres.Store)
	reader, owner := toolEvidenceOwnerReader(t, store, run.ownerID)
	for _, expected := range []struct {
		callID, tool string
		stepStatus   task.StepStatus
		operation    task.OperationStatus
	}{
		{searchDSHNewsSearchCallID, "morde_web_search", task.StepFailed, task.OperationFailed},
		{searchDSHNewsReadCallID, "morde_web_read", task.StepSucceeded, task.OperationSucceeded},
	} {
		index := slices.IndexFunc(run.details.Steps, func(s task.Step) bool { return s.ToolCallKey == expected.callID })
		if index < 0 {
			t.Fatalf("missing step for call %s", expected.callID)
		}
		step := run.details.Steps[index]
		op, err := store.GetMCPConnectorOperation(t.Context(), run.ownerID, run.taskID, app.BuiltinSearchMCPConnectorID, app.AgentOperationKey(expected.callID))
		if err != nil || op.TaskID != run.taskID || op.CallID != expected.callID || op.Status != expected.operation ||
			step.TaskID != op.TaskID || step.ToolName != expected.tool || step.Status != expected.stepStatus || step.Attempt != 1 || len(step.RequestDigest) != sha256.Size {
			t.Fatalf("step/operation mismatch: call=%s step=%s/%d/%s operation=%s/%s err=%v",
				expected.callID, step.ID, step.Attempt, step.Status, op.ID, op.Status, err)
		}
		detail, err := reader.GetStepDetail(t.Context(), owner, run.taskID, step.ID)
		if err != nil || detail.DetailState != "available" || detail.Result == nil || detail.Input == nil {
			t.Fatalf("read authorized detail for %s: state=%s err=%v", step.ID, detail.DetailState, err)
		}
		var duration *int64
		if detail.Execution != nil {
			duration = detail.Execution.DurationMS
		}
		var receipt struct {
			IsError bool     `json:"is_error"`
			Text    []string `json:"text"`
		}
		if err := json.Unmarshal([]byte(op.Result), &receipt); err != nil || len(receipt.Text) != 1 ||
			receipt.IsError != (expected.operation == task.OperationFailed) {
			t.Fatalf("invalid persisted tool receipt for %s, err=%v", expected.callID, err)
		}
		if expected.operation == task.OperationSucceeded && receipt.Text[0] != searchDSHNewsPageResult {
			t.Fatalf("successful receipt for %s lost the fixed endpoint's page", expected.callID)
		}
		if expected.operation == task.OperationFailed && (strings.Contains(op.Result, searchDSHConfirmedSearchFailure) ||
			strings.Contains(*detail.Result, searchDSHConfirmedSearchFailure)) {
			t.Fatalf("failure receipt for %s exposed the provider's raw error", expected.callID)
		}
		evidence := detail.ToolEvidence
		if evidence == nil || evidence.CallID != expected.callID || step.TaskRevision == nil ||
			evidence.TaskRevision != *step.TaskRevision || evidence.Attempt != step.Attempt || evidence.Status != step.Status ||
			evidence.RequestSHA256 != fmt.Sprintf("%x", step.RequestDigest) || evidence.ModelUsage != nil {
			t.Fatalf("authorized tool evidence did not match the stored action: step=%s evidence=%+v", step.ID, evidence)
		}
		if evidence.Receipt == nil || evidence.Receipt.Source != "mcp" || evidence.Receipt.OperationID != op.ID ||
			evidence.Receipt.ResultSHA256 != fmt.Sprintf("%x", sha256.Sum256([]byte(op.Result))) {
			t.Fatalf("step %s has no matching confirmed ledger result: %+v", step.ID, evidence.Receipt)
		}
		replayed, err := store.CompleteMCPConnectorOperation(t.Context(), op, "worker-tool-evidence", op.Status, op.Result)
		if err != nil || replayed.ID != op.ID || replayed.Status != op.Status || replayed.Result != op.Result || !replayed.UpdatedAt.Equal(op.UpdatedAt) {
			t.Fatalf("redelivering the receipt changed operation %s: replay=%s/%s err=%v", op.ID, replayed.ID, replayed.Status, err)
		}
		afterReplay, err := reader.GetStepDetail(t.Context(), owner, run.taskID, step.ID)
		if err != nil || afterReplay.StepID != step.ID || afterReplay.ToolEvidence == nil || afterReplay.ToolEvidence.Receipt == nil ||
			*afterReplay.ToolEvidence.Receipt != *evidence.Receipt || afterReplay.ToolEvidence.Attempt != step.Attempt {
			t.Fatalf("duplicate receipt changed authorized step %s: err=%v", step.ID, err)
		}
		record, err := json.Marshal(map[string]any{
			"task_id": run.taskID, "attempt": step.Attempt, "step_id": step.ID, "tool": expected.tool, "call_id": op.CallID,
			"task_revision": step.TaskRevision, "request_digest": fmt.Sprintf("%x", step.RequestDigest),
			"operation_id": op.ID, "operation_status": op.Status, "step_status": step.Status, "receipt_is_error": receipt.IsError,
			"ledger_receipt_sha256": fmt.Sprintf("%x", sha256.Sum256([]byte(op.Result))),
			"authorized_input":      *detail.Input, "authorized_result": *detail.Result, "execution_duration_ms": duration,
			"tool_evidence": evidence, "replayed_operation_id": replayed.ID,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("tool evidence %s", record)
		if duration == nil || *duration < toolEvidenceEndpointLatency.Milliseconds() {
			t.Errorf("call %s duration did not include the endpoint's response latency", op.CallID)
		}
	}
	if calls := provider.callNames(); !slices.Equal(calls, []string{"searxng_web_search", "web_url_read"}) {
		t.Fatalf("local endpoint received %v after receipt redelivery, want one search and one read", calls)
	}
}

func TestCloudDSHToolEvidenceKeepsMissingReceiptUnknown(t *testing.T) {
	provider := &searchDSHNewsAdapter{}
	adapter := loopbackToolEvidenceEndpoint(t, provider, true)
	run := runSearchDSHWorkerTask(t, "Find the synthetic research update.", "worker-tool-evidence-unknown",
		"worker-tool-evidence-unknown", adapter, nil, nil, func(id string) CloudDSHModels {
			return &searchDSHNewsModel{taskID: id}
		})
	if !slices.Equal(provider.callNames(), []string{"searxng_web_search"}) || run.details.Task.Status != task.StatusWaitingUser ||
		run.details.Task.WaitingReason != "mcp_result_unknown" {
		t.Fatalf("missing receipt did not leave the one dispatched call unknown: calls=%v task=%s/%s",
			provider.callNames(), run.details.Task.Status, run.details.Task.WaitingReason)
	}
	store := run.store.(*storepostgres.Store)
	reader, owner := toolEvidenceOwnerReader(t, store, run.ownerID)
	idx := slices.IndexFunc(run.details.Steps, func(step task.Step) bool { return step.ToolCallKey == searchDSHNewsSearchCallID })
	if idx < 0 {
		t.Fatal("missing the original dispatched step")
	}
	step := run.details.Steps[idx]
	op, err := store.GetMCPConnectorOperation(t.Context(), run.ownerID, run.taskID, app.BuiltinSearchMCPConnectorID, app.AgentOperationKey(step.ToolCallKey))
	if err != nil || op.Status != task.OperationUnknown || step.Status != task.StepUnknown || step.Attempt != 1 {
		t.Fatalf("unconfirmed ledger/step state=%s/%s attempt=%d err=%v", op.Status, step.Status, step.Attempt, err)
	}
	detail, err := reader.GetStepDetail(t.Context(), owner, run.taskID, step.ID)
	if err != nil || detail.DetailState != "available" || detail.ToolEvidence == nil {
		t.Fatalf("missing authorized evidence for the dispatched step: state=%s err=%v", detail.DetailState, err)
	}
	evidence := detail.ToolEvidence
	if evidence.CallID != op.CallID || evidence.Status != task.StepUnknown || evidence.Attempt != step.Attempt || evidence.ModelUsage != nil ||
		evidence.Receipt == nil || evidence.Receipt.Source != "mcp" || evidence.Receipt.OperationID != op.ID || evidence.Receipt.ResultSHA256 != "" {
		t.Fatalf("unknown action was not associated with the original call or was given a confirmed receipt: %+v", evidence)
	}
	record, err := json.Marshal(map[string]any{"task_id": run.taskID, "step_id": step.ID, "attempt": step.Attempt,
		"call_id": op.CallID, "operation_id": op.ID, "operation_status": op.Status, "tool_evidence": evidence})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("unconfirmed tool evidence %s", record)
}

func loopbackToolEvidenceEndpoint(t *testing.T, provider *searchDSHNewsAdapter, dropReceipt bool) app.MCPConnectorToolClient {
	t.Helper()
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var arguments json.RawMessage
		if r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&arguments) != nil {
			http.Error(w, "invalid test tool request", http.StatusBadRequest)
			return
		}
		result, err := provider.CallTool(r.Context(), "", nil, strings.TrimPrefix(r.URL.Path, "/"), arguments)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if dropReceipt {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		// The measured interval must include time the endpoint spent returning this receipt.
		time.Sleep(toolEvidenceEndpointLatency)
		if err := json.NewEncoder(w).Encode(result); err != nil {
			t.Errorf("write local tool receipt: %v", err)
		}
	}))
	t.Cleanup(endpoint.Close)
	return searchDSHRepeatAdapter(func(ctx context.Context, target string, headers http.Header, name string, args json.RawMessage) (app.MCPConnectorToolResult, error) {
		if target != "" || len(headers) != 0 {
			return app.MCPConnectorToolResult{}, errors.New("unexpected connector target or credentials")
		}
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.URL+"/"+name, bytes.NewReader(args))
		if err != nil {
			return app.MCPConnectorToolResult{}, err
		}
		response, err := endpoint.Client().Do(request)
		if err != nil {
			return app.MCPConnectorToolResult{}, err
		}
		var result app.MCPConnectorToolResult
		err = json.NewDecoder(response.Body).Decode(&result)
		if err = errors.Join(err, response.Body.Close()); err != nil {
			return app.MCPConnectorToolResult{}, fmt.Errorf("read local tool receipt: %w", err)
		}
		if response.StatusCode != http.StatusOK {
			return app.MCPConnectorToolResult{}, fmt.Errorf("unexpected local tool status %d", response.StatusCode)
		}
		return result, nil
	})
}

func toolEvidenceOwnerReader(t *testing.T, store *storepostgres.Store, ownerID string) (*app.TaskService, identity.Principal) {
	t.Helper()
	audit, err := app.NewAuditService(store)
	if err != nil {
		t.Fatal(err)
	}
	credentials, err := app.NewCredentialService(store, store, store, audit, app.CredentialOptions{
		SessionTTL: time.Hour, TicketTTL: time.Minute, LoginLimit: 5, LoginWindow: time.Minute,
	}, f01DefaultHosts{})
	if err != nil {
		t.Fatal(err)
	}
	owner, err := credentials.VerifySession(t.Context(), createF01Session(t, t.Context(), store, ownerID))
	if err != nil {
		t.Fatal(err)
	}
	reader, err := app.NewTaskService(store, credentials, f01ConfiguredModels{})
	if err != nil {
		t.Fatal(err)
	}
	// Use the encryption key configured by runSearchDSHWorkerTask.
	sealer, err := app.NewSealer(bytes.Repeat([]byte{0x71}, 32))
	if err != nil {
		t.Fatal(err)
	}
	if err := reader.SetTaskStepDetailSealer(sealer); err != nil {
		t.Fatal(err)
	}
	return reader, owner
}
