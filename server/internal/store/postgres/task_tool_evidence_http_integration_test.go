package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"morde/server/internal/api"
	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/audit"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
)

func TestTaskToolEvidenceHTTPAuditsOnlyAuthorizedContent(t *testing.T) {
	fixture, _, _, fence, _ := revisionGatewayFixture(t)
	ctx := context.Background()
	store := fixture.store
	ownerID, taskID := fence.OwnerID, fence.TaskID
	const callID = "evidence-http-call"
	const privateResult = "owner-only evidence fixture body"
	const sensitiveArgument = "fixture-private-argument-419"
	sealer, err := app.NewSealer(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	call := app.ModelToolCall{CallID: callID, Name: "morde_web_read",
		Arguments: `{"url":"https://fixture.invalid/file?api_key=` + sensitiveArgument + `"}`}
	stepID, requestHash := commitToolEvidenceReadFixture(t, store, sealer, fence, call,
		app.TaskStepDetailDocument{Object: "public source", Input: "Read the selected source.", Result: privateResult})
	auditor, err := app.NewAuditService(store)
	if err != nil {
		t.Fatal(err)
	}
	credentials, err := app.NewCredentialService(store, store, store, auditor, app.CredentialOptions{
		SessionTTL: time.Hour, TicketTTL: time.Minute, LoginLimit: 2, LoginWindow: time.Minute,
	}, credentialDefaultHostNoop{})
	if err != nil {
		t.Fatal(err)
	}
	tasks, err := app.NewTaskService(store, credentials, k4FixtureModelCatalog{})
	if err != nil {
		t.Fatal(err)
	}
	if err := tasks.SetTaskStepDetailSealer(sealer); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	logger := zap.New(zapcore.NewCore(zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig()), zapcore.AddSync(&logs), zap.DebugLevel))
	exporter := tracetest.NewInMemoryExporter()
	traces := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	t.Cleanup(func() {
		if err := traces.Shutdown(ctx); err != nil {
			t.Errorf("shut down HTTP tracing: %v", err)
		}
	})
	router, err := api.New(api.Deps{Hosts: k4FixtureHostService{}, TLSAuthorizer: k4FixtureHostService{},
		Verifier: credentials, Auth: nativeAcceptanceAuth{credentials: credentials}, Tasks: tasks},
		api.Options{Logger: logger, TracerProvider: traces, Metrics: prometheus.NewRegistry(), APIMaxBodyBytes: 1 << 20,
			MCPMaxBodyBytes: 1 << 20, SessionTTL: time.Hour, HostScheme: "http", PortalDomain: "morde.test",
			HostSuffix: "hosts.invalid", PreviewPortMin: 1024})
	if err != nil {
		t.Fatal(err)
	}
	read := func(session string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/tasks/"+taskID+"/steps/"+stepID, nil)
		req.AddCookie(&http.Cookie{Name: "ch_portal", Value: session})
		resp := httptest.NewRecorder()
		router.ServeHTTP(resp, req)
		return resp
	}
	ownerSession := hostMemberRevocationCreateSession(t, store, ownerID)
	stranger := createPreRetirementTestUser(t, store, 8, 20_000, 40_000)
	strangerSession := hostMemberRevocationCreateSession(t, store, stranger.ID)
	foreign := read(strangerSession)
	if foreign.Code != http.StatusNotFound || strings.Contains(foreign.Body.String(), privateResult) ||
		strings.Contains(foreign.Body.String(), callID) || strings.Contains(foreign.Body.String(), sensitiveArgument) {
		t.Fatalf("foreign step read: status=%d", foreign.Code)
	}
	response := read(ownerSession)
	if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "no-store" || strings.Contains(response.Body.String(), sensitiveArgument) {
		t.Fatalf("owner step read: status=%d, cache=%q", response.Code, response.Header().Get("Cache-Control"))
	}
	var detail struct {
		Result   string `json:"result"`
		Evidence *struct {
			CallID        string          `json:"call_id"`
			TaskRevision  int64           `json:"task_revision"`
			Attempt       int64           `json:"attempt"`
			Status        task.StepStatus `json:"status"`
			RequestSHA256 string          `json:"request_sha256"`
			ModelUsage    json.RawMessage `json:"model_usage"`
		} `json:"tool_evidence"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &detail); err != nil || detail.Result != privateResult {
		t.Fatalf("authorized encrypted step body did not round-trip: %v", err)
	}
	evidence := detail.Evidence
	if evidence == nil || evidence.CallID != callID || evidence.TaskRevision != fence.TaskRevision || evidence.Attempt != 1 ||
		evidence.Status != task.StepSucceeded || evidence.RequestSHA256 != hex.EncodeToString(requestHash[:]) || string(evidence.ModelUsage) != "null" {
		t.Fatal("HTTP tool evidence did not match its stored step and unattributed usage")
	}
	if _, err := store.pool.Exec(ctx, "DELETE FROM task_step_details WHERE task_id=$1 AND step_id=$2", taskID, stepID); err != nil {
		t.Fatal(err)
	}
	expired := read(ownerSession)
	var unavailable app.TaskStepDetail
	if err := json.Unmarshal(expired.Body.Bytes(), &unavailable); err != nil || expired.Code != http.StatusOK ||
		unavailable.DetailState != "expired" || unavailable.Result != nil || strings.Contains(expired.Body.String(), callID) {
		t.Fatalf("expired step read: status=%d state=%q err=%v", expired.Code, unavailable.DetailState, err)
	}
	entries, err := store.ListAuditLogs(ctx, app.AuditFilter{Target: taskID, Action: string(audit.ActionTaskStepDetailRead), Limit: 10})
	expectedAudit := audit.Entry{ActorID: ownerID, ActorKind: audit.ActorSession, Action: audit.ActionTaskStepDetailRead,
		Target: taskID, Detail: map[string]any{"step_id": stepID}}
	if err != nil || len(entries) != 1 || !reflect.DeepEqual(entries[0].Entry, expectedAudit) {
		t.Fatalf("expected a single owner audit containing only task and step identifiers: count=%d err=%v", len(entries), err)
	}
	spans := exporter.GetSpans()
	traceJSON, err := json.Marshal(spans)
	if err != nil || len(spans) == 0 || logs.Len() == 0 {
		t.Fatalf("HTTP trace or log evidence is missing: spans=%d log_bytes=%d err=%v", len(spans), logs.Len(), err)
	}
	for _, value := range []string{privateResult, sensitiveArgument, ownerSession, strangerSession} {
		if bytes.Contains(logs.Bytes(), []byte(value)) || bytes.Contains(traceJSON, []byte(value)) {
			t.Fatal("HTTP logs or traces included private evidence or a credential")
		}
	}
}

func TestTaskToolEvidenceReadsOnlyMatchingSettledModelUsage(t *testing.T) {
	fixture, preparation := taskModelBudgetPreparationFixture(t)
	ctx := context.Background()
	store := fixture.store
	plan, err := store.PrepareTaskModelBudget(ctx, preparation)
	if err != nil {
		t.Fatal(err)
	}
	reservation := finalizeTestModelBudgetReservation(t, preparation, plan)
	if err := store.BeginModelCallDispatch(ctx, reservation); err != nil {
		t.Fatal(err)
	}
	const callID = "usage-read-tool-call"
	call := app.ModelToolCall{CallID: callID, Name: "morde_web_read", Arguments: `{"url":"https://fixture.invalid/report"}`}
	usage := app.ModelUsage{Known: true, InputTokens: 13, OutputTokens: 7}
	response := app.ModelResponse{ToolCalls: []app.ModelToolCall{call}, StopReason: "tool_calls", Usage: usage}
	sealer, err := app.NewSealer(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	stored, err := app.SealTaskModelResponse(sealer, reservation, response)
	if err != nil {
		t.Fatal(err)
	}
	fence := reservation.Task
	ref := app.TaskToolModelReference{LedgerCallID: reservation.CallID, TaskRevision: fence.TaskRevision,
		ResponseSHA256: hex.EncodeToString(stored.Digest)}
	document := app.TaskStepDetailDocument{Object: "public source", Input: "Read requested source.", Result: "Source was read.", ModelReference: &ref}
	stepID, _ := commitToolEvidenceReadFixture(t, store, sealer, *fence, call, document)
	tasks, err := app.NewTaskService(store, k4FixtureAuthorization{}, k4FixtureModelCatalog{})
	if err != nil {
		t.Fatal(err)
	}
	if err := tasks.SetTaskStepDetailSealer(sealer); err != nil {
		t.Fatal(err)
	}
	principal := identity.Principal{UserID: fence.InitiatorID, Kind: identity.KindSession, Role: identity.RoleUser}
	detail, err := tasks.GetStepDetail(ctx, principal, fence.TaskID, stepID)
	if err != nil || detail.ToolEvidence == nil || detail.ToolEvidence.ModelUsage != nil {
		t.Fatalf("an unsettled response should leave model usage unknown: %v", err)
	}
	if err := store.SettleModelCall(ctx, app.ModelCallSettlement{Source: app.ModelCallTask, OwnerID: reservation.OwnerID,
		CallID: reservation.CallID, Usage: usage, TaskCall: &reservation,
		ResponseCiphertext: stored.Ciphertext, ResponseDigest: stored.Digest}); err != nil {
		t.Fatal(err)
	}
	detail, err = tasks.GetStepDetail(ctx, principal, fence.TaskID, stepID)
	expected := app.TaskStepToolModelUsage{TaskToolModelReference: ref, InputTokens: usage.InputTokens, OutputTokens: usage.OutputTokens}
	if err != nil || detail.ToolEvidence == nil || detail.ToolEvidence.CallID != callID ||
		detail.ToolEvidence.ModelUsage == nil || *detail.ToolEvidence.ModelUsage != expected {
		t.Fatalf("the returned tool call did not use its exact settled gateway record: %v", err)
	}
	otherDigest := sha256.Sum256([]byte("a different response of the same digest length"))
	mismatch := ref
	mismatch.ResponseSHA256 = hex.EncodeToString(otherDigest[:])
	for _, check := range []struct {
		name, actorID, taskID, stepID string
		ref                           app.TaskToolModelReference
	}{
		{"different actor", mustID(t, domain.NewUserID), fence.TaskID, stepID, ref},
		{"different task", fence.InitiatorID, mustID(t, domain.NewTaskID), stepID, ref},
		{"different step", fence.InitiatorID, fence.TaskID, mustID(t, domain.NewStepID), ref},
		{"different response digest", fence.InitiatorID, fence.TaskID, stepID, mismatch},
	} {
		got, err := store.GetTaskStepToolModelUsage(ctx, check.actorID, check.taskID, check.stepID, check.ref)
		if err != nil || got != nil {
			t.Errorf("%s returned model usage: present=%t err=%v", check.name, got != nil, err)
		}
	}
}

func commitToolEvidenceReadFixture(t *testing.T, store *Store, sealer *app.Sealer, fence app.ModelTaskFence,
	call app.ModelToolCall, document app.TaskStepDetailDocument) (string, [sha256.Size]byte) {
	t.Helper()
	ctx := context.Background()
	stepID := mustID(t, domain.NewStepID)
	plain, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := sealer.SealWithAAD(plain, aadForTaskStepDetail(fence.OwnerID, fence.TaskID, stepID, fence.TaskRevision))
	if err != nil {
		t.Fatal(err)
	}
	detailHash := sha256.Sum256(plain)
	requestHash, err := app.AgentToolCallRequestDigest(call)
	if err != nil {
		t.Fatal(err)
	}
	var sequence int64
	if err := store.pool.QueryRow(ctx, "SELECT COALESCE(MAX(sequence),0)+1 FROM task_steps WHERE task_id=$1", fence.TaskID).Scan(&sequence); err != nil {
		t.Fatal(err)
	}
	step := task.Step{ID: stepID, TaskID: fence.TaskID, Sequence: sequence, Kind: "tool", Status: task.StepSucceeded, Title: "Read source"}
	event, err := json.Marshal(map[string]any{"step_id": stepID, "sequence": sequence, "kind": step.Kind, "status": step.Status, "title": step.Title})
	if err != nil {
		t.Fatal(err)
	}
	current, err := store.GetTask(ctx, fence.TaskID, fence.OwnerID)
	if err != nil {
		t.Fatal(err)
	}
	taskUsage := current.Task.Usage
	taskUsage.ToolCalls++
	_, err = store.CommitTaskProgress(ctx, app.TaskProgress{TaskID: fence.TaskID, LeaseOwner: fence.LeaseOwner,
		LeaseVersion: fence.LeaseVersion, Status: task.StatusRunning, CurrentStep: stepID, Steps: []task.Step{step}, Usage: taskUsage,
		Event: task.Event{TaskID: fence.TaskID, Type: "task.step", Payload: event},
		ToolCall: &app.TaskToolCallProgress{AgentSessionID: fence.AgentSessionID, AgentInstanceID: fence.AgentInstanceID,
			AgentGeneration: fence.AgentGeneration, AuthorizationVersion: fence.AuthorizationVersion, TaskRevision: fence.TaskRevision,
			CallKey: call.CallID, ToolName: call.Name, RequestDigest: requestHash[:], Phase: string(step.Status), DetailState: "available",
			DetailCiphertext: sealed, DetailSHA256: detailHash[:], DetailSizeBytes: int32(len(plain))}})
	if err != nil {
		t.Fatal(err)
	}
	return stepID, requestHash
}
