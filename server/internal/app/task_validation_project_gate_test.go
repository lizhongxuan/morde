package app

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"morde-runtime/contract"

	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
)

func TestProjectGatePlanScopeUsesWholeSelectedDirectory(t *testing.T) {
	for _, check := range []task.PlanVerificationCheck{
		{Kind: task.PlanVerificationCheckBuild, Command: "go build ./...", WorkingDirectory: "server", ScopeMode: task.PlanVerificationScopeFullSuite, CoveragePaths: []string{"server"}},
		{Kind: task.PlanVerificationCheckTypecheck, Command: "npm run typecheck", WorkingDirectory: "web/portal", ScopeMode: task.PlanVerificationScopeFullSuite, CoveragePaths: []string{"web/portal"}},
		{Kind: task.PlanVerificationCheckLint, Command: "make lint", WorkingDirectory: "server", ScopeMode: task.PlanVerificationScopeFullSuite, CoveragePaths: []string{"server"}},
	} {
		_, _, ok := projectGatePlanScope(&check)
		if !ok {
			t.Fatalf("supported project check rejected: %+v", check)
		}
		check.CoveragePaths = []string{"."}
		if _, _, ok := projectGatePlanScope(&check); ok {
			t.Fatal("a different coverage scope selected the isolated runner")
		}
	}
}

func TestFailedProjectGateKeepsAttestedEvidenceAfterRedaction(t *testing.T) {
	revision, checkpoint := int64(4), int64(9)
	current := task.Task{ID: "q1234567", WorkspaceID: "w1234567", CurrentRevision: &revision, WorkspaceCheckpointRevision: &checkpoint}
	check := task.PlanVerificationCheck{Kind: task.PlanVerificationCheckBuild, Basis: task.PlanVerificationCheckRiskSelected,
		Command: "go build ./...", WorkingDirectory: "server", ScopeMode: task.PlanVerificationScopeFullSuite, CoveragePaths: []string{"server"}}
	digest := sha256.Sum256([]byte("plan-bound check request"))
	gate := &contract.ProjectGateReceipt{OperationID: "o12345678", DefinitionSHA256: strings.Repeat("a", 64)}
	runtimeResult, err := json.Marshal(taskStepShellOutput{ExitCode: 1, Stderr: "compiler diagnostics", TaskID: current.ID,
		WorkspaceID: current.WorkspaceID, BindingVersion: 3, WorkspaceViewID: "v" + strings.Repeat("f", 64),
		WorkspaceCheckpointRevision: &checkpoint, WorkspaceSnapshotSHA256Before: strings.Repeat("d", 64),
		WorkspaceSnapshotSHA256After: strings.Repeat("d", 64), ProjectGateReceipt: gate})
	if err != nil {
		t.Fatal(err)
	}
	attested, ok := attestTaskValidationShellResult(current, 2, "verify", check, 3, digest[:], string(runtimeResult))
	if !ok {
		t.Fatal("failed project check was not bound to the plan")
	}
	redacted := safeCloudDSHToolFailureResult(runtimeToolShellExec, AgentToolResult{Status: AgentToolFailed, Output: attested})
	var saved taskStepShellOutput
	if err := decodeStrictRuntimeResult([]byte(redacted.Output), &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Stderr != "" || saved.ProjectGateReceipt != nil || saved.VerificationCheck == nil ||
		saved.VerificationCheck.ProjectGate == nil || *saved.VerificationCheck.ProjectGate != *gate {
		t.Fatalf("redacted result did not preserve the attested gate identity: %+v", saved)
	}
}

func TestProjectGateAllowsBoundedTimeout(t *testing.T) {
	checkpoint := int64(0)
	check := &task.PlanVerificationCheck{Kind: task.PlanVerificationCheckBuild, Basis: task.PlanVerificationCheckRiskSelected,
		Command: "go build ./...", WorkingDirectory: "server", ScopeMode: task.PlanVerificationScopeFullSuite, CoveragePaths: []string{"server"}}
	details := TaskDetails{Task: task.Task{WorkspaceID: "w1234567", WorkspaceCheckpointRevision: &checkpoint},
		Plan: &task.Plan{Steps: []task.PlanStep{{ID: "build", VerificationCheck: check}}}}
	metadata := cloudDSHPlanStepArguments{HasStepID: true, StepID: "build"}
	for _, test := range []struct {
		timeout string
		valid   bool
	}{{"1", true}, {"300", true}, {"0", false}, {"301", false}, {"1.5", false}} {
		call := ModelToolCall{Name: runtimeToolShellExec, Arguments: `{"workspace_id":"w1234567","command":"go build ./...","cwd":"/home/gem/workspace/w1234567/server","timeout":` + test.timeout + `}`}
		_, err := cloudDSHVerificationCheckForCall(details, metadata, call)
		if (err == nil) != test.valid {
			t.Fatalf("timeout %s: error=%v, valid=%t", test.timeout, err, test.valid)
		}
	}
}

func TestProjectGateSnapshotFailureDoesNotDispatchOrBecomeUnknown(t *testing.T) {
	fixture := newRuntimeToolExecutorFixture(t, []runtimeToolHandlerSpec{{
		capability: "shell.exec", action: "run", result: `{"exit_code":0,"stdout":"ok","stderr":"","stdout_truncated":false,"stderr_truncated":false,"timed_out":false}`,
	}})
	request, preparation := fixture.prepared(runtimeToolShellExec, `{"workspace_id":"w1234567","command":"go build ./..."}`, identity.ScopeComputerOperate)
	fixture.persistOperation(request)
	check := &task.PlanVerificationCheck{Kind: task.PlanVerificationCheckBuild, Basis: task.PlanVerificationCheckRiskSelected,
		Command: "go build ./...", ScopeMode: task.PlanVerificationScopeFullSuite, CoveragePaths: []string{"."}}
	activity := cloudDSHToolActivity{current: fixture.store.details.Task, verificationCheck: check}
	ctx := context.WithValue(context.Background(), cloudDSHToolActivityKey{}, activity)
	previous := fixture.wrap
	fixture.wrap = func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			if strings.HasSuffix(request.URL.Path, "/workspace-view/manifest") {
				http.Error(writer, "snapshot unavailable", http.StatusServiceUnavailable)
				return
			}
			previous(next).ServeHTTP(writer, request)
		})
	}
	result, err := fixture.executor.Execute(ctx, request, preparation)
	if err != nil || result.Status != AgentToolFailed || result.Output != `{"error":"project_gate_unavailable"}` ||
		fixture.handlers["shell.exec"].calls.Load() != 0 {
		t.Fatalf("snapshot preflight = %+v, %v; shell dispatches = %d", result, err, fixture.handlers["shell.exec"].calls.Load())
	}
	redacted := safeCloudDSHToolFailureResult(runtimeToolShellExec, result)
	if redacted.Output != result.Output {
		t.Fatalf("safe preflight failure was lost: %q", redacted.Output)
	}
}
