package worker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"morde/server/internal/app"
	"morde/server/internal/domain/task"
)

type startupFailureProbe struct {
	*cloudDSHTestTools
	diagnostics []app.AgentRecoveryDiagnostic
	beforePause func()
}

type selectedMCPCapacityProbe struct{ *startupFailureProbe }

func (selectedMCPCapacityProbe) Definitions(context.Context, task.Task) ([]app.AgentToolDefinition, error) {
	return nil, app.ErrCloudDSHSelectedMCPToolCapacity
}

type stoppedRecoveryProbe struct {
	*startupFailureProbe
	priorStopped bool
	attempts     int
	paused       bool
	recovery     app.AgentRecoveryDiagnostic
}

func (p *stoppedRecoveryProbe) PauseStoppedRecoveryDiagnostic(_ context.Context, _ task.Task, diagnostic app.AgentRecoveryDiagnostic) error {
	p.attempts++
	if !p.priorStopped {
		return errors.New("prior Task stop is unconfirmed")
	}
	p.paused = true
	p.recovery = diagnostic
	return nil
}

type taskSpecificToolCapability struct{ unsupportedTask string }

func (c taskSpecificToolCapability) TaskToolCapability(_ context.Context, value task.Task) (bool, error) {
	return value.ID != c.unsupportedTask, nil
}

type untrustedStartupStageError struct{}

func (untrustedStartupStageError) Error() string               { return "private startup failure" }
func (untrustedStartupStageError) RuntimeStartupStage() string { return "credential=do-not-log" }

type untrustedProtocolMismatchError struct{}

func (untrustedProtocolMismatchError) Error() string { return "untrusted failure" }
func (untrustedProtocolMismatchError) RuntimeStartupStage() string {
	return "runtime_protocol_mismatch"
}

type refusingAccountRuntimeSupervisor struct {
	CloudDSHAccountRuntimeSupervisor
	stage string
}

func (s refusingAccountRuntimeSupervisor) StartAccountRuntime(context.Context, app.AccountAgentRuntimeFence, []byte, time.Time) (CloudDSHAccountRuntimeProcess, error) {
	return CloudDSHAccountRuntimeProcess{}, cloudDSHStartupFailure(s.stage, "synthetic startup failure", errors.New("credential=do-not-record"))
}

type spoofingAccountRuntimeSupervisor struct {
	CloudDSHAccountRuntimeSupervisor
}

func (s spoofingAccountRuntimeSupervisor) StartAccountRuntime(context.Context, app.AccountAgentRuntimeFence, []byte, time.Time) (CloudDSHAccountRuntimeProcess, error) {
	return CloudDSHAccountRuntimeProcess{}, untrustedProtocolMismatchError{}
}

func (p *startupFailureProbe) PauseRecoveryDiagnostic(_ context.Context, _ task.Task, diagnostic app.AgentRecoveryDiagnostic) error {
	if p.beforePause != nil {
		p.beforePause()
	}
	p.diagnostics = append(p.diagnostics, diagnostic)
	return nil
}

func startupWebResearchTask(value task.Task) task.Task {
	value.ConversationContext = &task.ConversationContext{
		OwnerID: value.OwnerID, InitiatorID: value.InitiatorID, ConversationID: value.ConversationID,
		Scope: "personal", ThroughSequence: 0, Digest: bytes.Repeat([]byte{3}, 32),
		AgentToolProfile: task.AgentToolProfileWebResearch,
	}
	return value
}

func TestFreshSelectedMCPToolCapacityReportsWithoutDispatch(t *testing.T) {
	executor, _, instances, checkpoints, models, value := cloudDSHFixture(t)
	probe := &startupFailureProbe{cloudDSHTestTools: &cloudDSHTestTools{}}
	executor.options.Tools = selectedMCPCapacityProbe{probe}
	executor.options.ToolCapabilities = cloudDSHTestToolCapability{allowed: true}
	err := executor.ExecuteTask(context.Background(), value)
	if !errors.Is(err, app.ErrCloudDSHSelectedMCPToolCapacity) {
		t.Fatalf("startup should retain the selected MCP capacity reason: %v", err)
	}
	if len(probe.diagnostics) != 1 || probe.diagnostics[0].ReasonCode != app.AgentRecoveryReasonFreshSelectedMCPToolCapacity ||
		probe.diagnostics[0].FailureStage != string(cloudDSHPreModelToolSetup) {
		t.Fatalf("expected one identified startup failure, got %+v", probe.diagnostics)
	}
	if !instances.wasStopped || len(models.calls) != 0 || len(probe.calls) != 0 || len(checkpoints.commands) != 0 {
		t.Fatal("startup failure should settle the unused runtime without model or tool work")
	}
	if message := app.TaskTerminalDeliveryFailureExplanation(probe.diagnostics[0].ReasonCode); !strings.Contains(message, "所选连接器") {
		t.Fatalf("original conversation should explain the blocked connector: %q", message)
	}
}

// This uses the real account Node/DSH fixture, but no provider or network.
// The exact unsupported/disabled/unavailable reasons prevent mistaking these
// known, undispatched failures for an unknown result from an old operation.
func TestFreshWebResearchStartupFailuresReportBeforeAnyModelOrTool(t *testing.T) {
	for _, tc := range []struct {
		name, reason         string
		toolsAllowed         bool
		toolsDisabled        bool
		noCapabilityProvider bool
		capabilityErr        error
		needStopped          bool
	}{
		{name: "model cannot use tools", reason: "fresh_web_model_tools_unsupported"},
		{name: "text only variant", reason: "fresh_web_tools_disabled", toolsAllowed: true, toolsDisabled: true},
		{name: "model capability unavailable", reason: "fresh_web_capability_unavailable", capabilityErr: errors.New("synthetic private credential=do-not-record")},
		{name: "model capability provider missing", reason: "fresh_web_capability_unavailable", noCapabilityProvider: true},
		{name: "required web tools unavailable", reason: "fresh_web_tools_unavailable", toolsAllowed: true, needStopped: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			executor, _, instances, checkpoints, models, value := cloudDSHFixture(t)
			value = startupWebResearchTask(value)
			value.ToolsDisabled = tc.toolsDisabled
			executor.options.ToolCapabilities = cloudDSHTestToolCapability{allowed: tc.toolsAllowed, err: tc.capabilityErr}
			if tc.noCapabilityProvider {
				executor.options.ToolCapabilities = nil
			}
			probe := &startupFailureProbe{cloudDSHTestTools: &cloudDSHTestTools{}}
			probe.beforePause = func() {
				instances.mu.Lock()
				defer instances.mu.Unlock()
				if tc.needStopped && !instances.wasStopped {
					t.Error("failure was published before the Task process stop was confirmed")
				}
			}
			executor.options.Tools = probe
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			runErr := executor.ExecuteTask(ctx, value)
			if runErr == nil || strings.Contains(runErr.Error(), "credential=do-not-record") {
				t.Fatalf("startup failure was swallowed or exposed private detail: %v", runErr)
			}
			if tc.capabilityErr != nil && !errors.Is(runErr, tc.capabilityErr) {
				t.Fatal("startup failure lost the original error identity")
			}
			if len(probe.diagnostics) != 1 || probe.diagnostics[0].Stage != "cloud_dsh_startup" || probe.diagnostics[0].ReasonCode != tc.reason {
				t.Fatalf("expected one safe startup diagnostic %q; got %+v", tc.reason, probe.diagnostics)
			}
			if len(models.calls) != 0 || len(probe.calls) != 0 || len(checkpoints.commands) != 0 {
				t.Fatalf("undispatched startup failure dispatched work: models=%d tools=%d checkpoints=%d", len(models.calls), len(probe.calls), len(checkpoints.commands))
			}
			if !tc.needStopped && instances.generation != 0 {
				t.Fatal("model capability preflight started an unnecessary Task runtime")
			}
		})
	}
}

func TestFreshOrdinaryStartupFailuresBeforeInstanceAreReported(t *testing.T) {
	for _, tc := range []struct {
		name, stage, reason string
	}{
		{name: "model capability"},
		{name: "conversation summary"},
		{name: "account runtime", stage: "runtime_supervisor_start"},
		{name: "invalid account runtime handshake", stage: "runtime_handshake_response"},
		{name: "incompatible account runtime protocol", stage: "runtime_protocol_mismatch", reason: "fresh_runtime_protocol_mismatch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			executor, _, instances, checkpoints, models, value := cloudDSHFixture(t)
			probe := &startupFailureProbe{cloudDSHTestTools: &cloudDSHTestTools{}}
			executor.options.Tools = probe
			switch tc.name {
			case "model capability":
				executor.options.ToolCapabilities = cloudDSHTestToolCapability{err: errors.New("credential=do-not-record")}
			case "conversation summary":
				value.ConversationContext = &task.ConversationContext{Summary: &task.ConversationContextSummary{}}
			case "account runtime", "invalid account runtime handshake", "incompatible account runtime protocol":
				executor.options.AccountRuntimes.options.Supervisor = refusingAccountRuntimeSupervisor{
					CloudDSHAccountRuntimeSupervisor: executor.options.AccountRuntimes.options.Supervisor, stage: tc.stage,
				}
			}
			err := executor.ExecuteTask(context.Background(), value)
			if err == nil || strings.Contains(err.Error(), "credential=do-not-record") {
				t.Fatalf("startup error missing or exposed private detail: %v", err)
			}
			wantReason := tc.reason
			if wantReason == "" {
				wantReason = "fresh_runtime_start_failed"
			}
			if len(probe.diagnostics) != 1 || probe.diagnostics[0].Stage != "cloud_dsh_startup" ||
				probe.diagnostics[0].ReasonCode != wantReason || probe.diagnostics[0].FailureStage != tc.stage {
				t.Fatalf("expected bounded pre-instance failure and stage %q, got %+v", tc.stage, probe.diagnostics)
			}
			if instances.generation != 0 || len(models.calls) != 0 || len(probe.calls) != 0 || len(checkpoints.commands) != 0 {
				t.Fatalf("startup failure dispatched Task work: instances=%d models=%d tools=%d checkpoints=%d",
					instances.generation, len(models.calls), len(probe.calls), len(checkpoints.commands))
			}
		})
	}
}

func TestFreshWebResearchWithoutBrokerNeverSendsInvalidStart(t *testing.T) {
	executor, _, instances, checkpoints, models, value := cloudDSHFixture(t)
	value = startupWebResearchTask(value)
	executor.options.Tools = nil
	err := executor.ExecuteTask(context.Background(), value)
	var failure cloudDSHFreshStartupError
	if !errors.As(err, &failure) || failure.diagnostic.ReasonCode != app.AgentRecoveryReasonFreshWebToolsUnavailable {
		t.Fatalf("missing Broker was not classified as unavailable: %v", err)
	}
	if instances.generation != 0 || len(models.calls) != 0 || len(checkpoints.commands) != 0 {
		t.Fatalf("missing Broker started Task work: instances=%d models=%d checkpoints=%d", instances.generation, len(models.calls), len(checkpoints.commands))
	}
}

type invalidStartupBindingProbe struct{ *startupFailureProbe }

func (*invalidStartupBindingProbe) ResolveHarnessBinding(_ context.Context, value task.Task, definitions []app.AgentToolDefinition) (app.CloudDSHHarnessBinding, error) {
	binding, err := app.BuildCloudDSHHarnessBinding(value, definitions)
	if err == nil {
		// The Node runtime rejects this unsupported binding in the same place
		// that an older runtime rejects the newer harness_binding field.
		binding.Version = 999
	}
	return binding, err
}

func TestFreshRuntimeRejectedStartReportsOnlyAfterConfirmedStop(t *testing.T) {
	executor, _, instances, checkpoints, models, value := cloudDSHFixture(t)
	probe := &startupFailureProbe{cloudDSHTestTools: &cloudDSHTestTools{}}
	probe.beforePause = func() {
		instances.mu.Lock()
		defer instances.mu.Unlock()
		if !instances.wasStopped {
			t.Error("start rejection was reported before process stop was confirmed")
		}
	}
	executor.options.Tools = &invalidStartupBindingProbe{probe}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	runErr := executor.ExecuteTask(ctx, value)
	if runErr == nil || len(probe.diagnostics) != 1 {
		t.Fatalf("expected one reported start rejection, err=%v diagnostic=%+v", runErr, probe.diagnostics)
	}
	diagnostic := probe.diagnostics[0]
	if diagnostic.Stage != "cloud_dsh_startup" || diagnostic.ReasonCode != "fresh_runtime_start_invalid" ||
		diagnostic.FailureStage != "task_protocol_start_invalid" {
		t.Fatalf("wrong protocol rejection diagnosis: %+v", diagnostic)
	}
	if len(models.calls) != 0 || len(probe.calls) != 0 || len(checkpoints.commands) != 0 {
		t.Fatalf("rejected startup dispatched work: models=%d tools=%d checkpoints=%d", len(models.calls), len(probe.calls), len(checkpoints.commands))
	}
}

func TestFreshStartupDoesNotReportUnconfirmedStop(t *testing.T) {
	executor, supervisor, instances, _, models, value := cloudDSHFixture(t)
	value = startupWebResearchTask(value)
	supervisor.badReceipt = true
	probe := &startupFailureProbe{cloudDSHTestTools: &cloudDSHTestTools{}}
	executor.options.Tools = probe
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	if err := executor.ExecuteTask(ctx, value); err == nil {
		t.Fatal("unconfirmed stop unexpectedly succeeded")
	}
	if len(probe.diagnostics) != 0 || instances.wasStopped || len(models.calls) != 0 || len(probe.calls) != 0 {
		t.Fatalf("unconfirmed stop was reported as a known failure: diagnostics=%+v stopped=%t models=%d tools=%d",
			probe.diagnostics, instances.wasStopped, len(models.calls), len(probe.calls))
	}
}

func TestFreshStartupFailureLogAllowsOnlyBoundedCodes(t *testing.T) {
	const private = "credential=do-not-log"
	for _, tc := range []struct {
		name       string
		diagnostic app.AgentRecoveryDiagnostic
		wantStage  bool
	}{
		{name: "allowed stage", diagnostic: app.AgentRecoveryDiagnostic{Stage: app.AgentRecoveryStageCloudDSHStartup,
			ReasonCode: app.AgentRecoveryReasonFreshRuntimeStartInvalid, FailureStage: "task_protocol_start_invalid"}, wantStage: true},
		{name: "private stage", diagnostic: app.AgentRecoveryDiagnostic{Stage: app.AgentRecoveryStageCloudDSHStartup,
			ReasonCode: app.AgentRecoveryReasonFreshRuntimeStartInvalid, FailureStage: private}},
		{name: "private reason", diagnostic: app.AgentRecoveryDiagnostic{Stage: app.AgentRecoveryStageCloudDSHStartup,
			ReasonCode: private, FailureStage: "task_protocol_start_invalid"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			failure := cloudDSHFreshStartupError{diagnostic: tc.diagnostic, cause: errors.New(private)}
			core, logs := observer.New(zap.ErrorLevel)
			zap.New(core).Error("task execution stopped", taskExecutionStoppedFields("q1234567", failure)...)
			fields := logs.All()[0].ContextMap()
			if strings.Contains(fmt.Sprint(fields), private) || strings.Contains(failure.Error(), private) {
				t.Fatalf("private error leaked to diagnostic log: %v", fields)
			}
			if (fields["failure_code"] == "task_protocol_start_invalid") != tc.wantStage {
				t.Fatalf("unexpected startup stage in diagnostic log: %v", fields)
			}
		})
	}
	core, logs := observer.New(zap.ErrorLevel)
	zap.New(core).Error("task execution stopped", taskExecutionStoppedFields("q1234567",
		newCloudDSHFreshStartupError(app.AgentRecoveryReasonFreshWebCapabilityUnavailable, "", untrustedStartupStageError{}))...)
	if fields := logs.All()[0].ContextMap(); strings.Contains(fmt.Sprint(fields), private) {
		t.Fatalf("untrusted startup stage leaked to logs: %v", fields)
	}
}

func TestWebResearchCapabilityFailureDoesNotInterruptAnotherTask(t *testing.T) {
	executor, _, instances, _, models, ordinary := cloudDSHFixture(t)
	web := startupWebResearchTask(ordinary)
	web.ID = "q2345678"
	web.ConversationContext.ConversationID = ordinary.ConversationID
	executor.options.ToolCapabilities = taskSpecificToolCapability{unsupportedTask: web.ID}
	probe := &startupFailureProbe{cloudDSHTestTools: &cloudDSHTestTools{}}
	executor.options.Tools = probe
	started := make(chan struct{})
	release := make(chan struct{})
	released := false
	defer func() {
		if !released {
			close(release)
		}
	}()
	models.complete = func(ctx context.Context, _ app.ModelCall) (app.ModelResponse, error) {
		close(started)
		select {
		case <-release:
			return app.ModelResponse{Text: "A normal text reply.", StopReason: "stop",
				Usage: app.ModelUsage{Known: true, InputTokens: 2, OutputTokens: 1}}, nil
		case <-ctx.Done():
			return app.ModelResponse{}, ctx.Err()
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	ordinaryDone := make(chan error, 1)
	go func() { ordinaryDone <- executor.ExecuteTask(ctx, ordinary) }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("ordinary task never started its model")
	}
	webErr := executor.ExecuteTask(ctx, web)
	if webErr == nil || len(probe.diagnostics) != 1 || probe.diagnostics[0].ReasonCode != "fresh_web_model_tools_unsupported" {
		t.Fatalf("web task did not stop at its own preflight: err=%v diagnostics=%+v", webErr, probe.diagnostics)
	}
	instances.mu.Lock()
	interrupted := instances.wasStopped
	instances.mu.Unlock()
	if interrupted {
		t.Fatal("web preflight interrupted another task")
	}
	select {
	case err := <-ordinaryDone:
		t.Fatalf("ordinary task stopped while web preflight ran: %v", err)
	default:
	}
	close(release)
	released = true
	select {
	case err := <-ordinaryDone:
		if !errors.Is(err, ErrCloudDSHCompletionPending) {
			t.Fatalf("ordinary task did not finish normally after web preflight: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("ordinary task did not finish after its model was released")
	}
}

func TestRecoveredWebCapabilityFailureKeepsPriorOutcomeUnconfirmed(t *testing.T) {
	executor, _, _, checkpoints, models, value := cloudDSHFixture(t)
	value = startupWebResearchTask(value)
	value.AgentInstanceID, value.AgentGeneration, value.AgentSessionID = "agent_previous", 1, "session_previous"
	value.AgentEngineVersion, value.AgentProfileVersion = cloudDSHEngineVersion, cloudDSHProfileVersion
	executor.options.ToolCapabilities = cloudDSHTestToolCapability{allowed: false}
	probe := &startupFailureProbe{cloudDSHTestTools: &cloudDSHTestTools{}}
	executor.options.Tools = probe
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	if err := executor.ExecuteTask(ctx, value); err == nil {
		t.Fatal("recovered web task unexpectedly succeeded without tools")
	}
	if len(probe.diagnostics) != 1 || probe.diagnostics[0].Stage != app.AgentRecoveryStageCloudDSHRun ||
		probe.diagnostics[0].ReasonCode != app.AgentRecoveryReasonUnclassifiedRuntime {
		t.Fatalf("recovered Task was mistaken for an undispatched fresh Task: %+v", probe.diagnostics)
	}
	if len(models.calls) != 0 || len(probe.calls) != 0 || len(checkpoints.commands) != 0 {
		t.Fatalf("recovery check dispatched new work: models=%d tools=%d checkpoints=%d", len(models.calls), len(probe.calls), len(checkpoints.commands))
	}
}

func TestRecoveredRuntimeRejectedStartRetainsItsSpecificSafeReason(t *testing.T) {
	executor, _, _, checkpoints, models, value := cloudDSHFixture(t)
	value.AgentInstanceID, value.AgentGeneration, value.AgentSessionID = "agent_previous", 1, "session_previous"
	value.AgentEngineVersion, value.AgentProfileVersion = cloudDSHEngineVersion, cloudDSHProfileVersion
	probe := &startupFailureProbe{cloudDSHTestTools: &cloudDSHTestTools{}}
	executor.options.Tools = &invalidStartupBindingProbe{probe}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	if err := executor.ExecuteTask(ctx, value); err == nil {
		t.Fatal("recovered Task unexpectedly accepted an invalid startup binding")
	}
	if len(probe.diagnostics) != 1 || probe.diagnostics[0].Stage != app.AgentRecoveryStageCloudDSHRun ||
		probe.diagnostics[0].ReasonCode != "runtime_start_invalid" {
		t.Fatalf("recovered startup rejection lost its bounded reason: %+v", probe.diagnostics)
	}
	if len(models.calls) != 0 || len(probe.calls) != 0 || len(checkpoints.commands) != 0 {
		t.Fatalf("rejected recovery dispatched new work: models=%d tools=%d checkpoints=%d", len(models.calls), len(probe.calls), len(checkpoints.commands))
	}
}

func TestRecoveredRuntimeStartupReasonDoesNotInferUnknownFailures(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cause error
		want  string
	}{
		{name: "different rejected startup stage", cause: errors.Join(errCloudDSHStartBeforeDispatch,
			cloudDSHStartupFailure("task_start_frame_send", "synthetic failure", nil)), want: app.AgentRecoveryReasonRuntimeStartFailedBeforeDispatch},
		{name: "same stage without no-dispatch marker", cause: cloudDSHStartupFailure("task_protocol_start_invalid", "synthetic failure", nil),
			want: app.AgentRecoveryReasonUnclassifiedRuntime},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probe := &startupFailureProbe{cloudDSHTestTools: &cloudDSHTestTools{}}
			if err := pauseCloudDSHRecovery(context.Background(), probe, task.Task{}, tc.cause); err != nil {
				t.Fatalf("record recovery diagnosis: %v", err)
			}
			if len(probe.diagnostics) != 1 || probe.diagnostics[0].ReasonCode != tc.want {
				t.Fatalf("unexpected recovery diagnosis: %+v", probe.diagnostics)
			}
		})
	}
}

func TestRecoveredRuntimeHandshakeMismatchWaitsOnlyForProvenStoppedAgent(t *testing.T) {
	for _, tc := range []struct {
		name         string
		startupStage string
		priorStopped bool
		wantAttempt  bool
	}{
		{name: "incompatible with confirmed stop", startupStage: "runtime_protocol_mismatch", priorStopped: true, wantAttempt: true},
		{name: "incompatible without stop proof", startupStage: "runtime_protocol_mismatch", wantAttempt: true},
		{name: "unconfirmed handshake is not a version mismatch", startupStage: "runtime_handshake_response", priorStopped: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			executor, _, instances, checkpoints, models, value := cloudDSHFixture(t)
			value.AgentInstanceID, value.AgentGeneration, value.AgentSessionID = "agent_previous", 1, "session_previous"
			value.AgentEngineVersion, value.AgentProfileVersion = cloudDSHEngineVersion, cloudDSHProfileVersion
			probe := &stoppedRecoveryProbe{startupFailureProbe: &startupFailureProbe{cloudDSHTestTools: &cloudDSHTestTools{}}, priorStopped: tc.priorStopped}
			executor.options.Tools = probe
			executor.options.AccountRuntimes.options.Supervisor = refusingAccountRuntimeSupervisor{
				CloudDSHAccountRuntimeSupervisor: executor.options.AccountRuntimes.options.Supervisor, stage: tc.startupStage,
			}
			err := executor.ExecuteTask(context.Background(), value)
			if err == nil {
				t.Fatal("incompatible recovered Task unexpectedly succeeded")
			}
			if (probe.attempts == 1) != tc.wantAttempt || probe.paused != (tc.wantAttempt && tc.priorStopped) {
				t.Fatalf("recovery stopped-proof behavior = attempts:%d paused:%t", probe.attempts, probe.paused)
			}
			if probe.paused && (probe.recovery.Stage != "cloud_dsh_run" || probe.recovery.ReasonCode != "runtime_protocol_mismatch") {
				t.Fatalf("recovery did not preserve the precise bounded reason: %+v", probe.recovery)
			}
			if len(probe.diagnostics) != 0 || instances.generation != 0 || len(models.calls) != 0 || len(probe.calls) != 0 || len(checkpoints.commands) != 0 {
				t.Fatalf("recovery falsely reported a fresh failure or dispatched new work: fresh=%+v agents=%d models=%d tools=%d checkpoints=%d",
					probe.diagnostics, instances.generation, len(models.calls), len(probe.calls), len(checkpoints.commands))
			}
		})
	}
}

func TestRecoveredRuntimeDoesNotTrustForgedProtocolFailureStage(t *testing.T) {
	executor, _, instances, checkpoints, models, value := cloudDSHFixture(t)
	value.AgentInstanceID, value.AgentGeneration, value.AgentSessionID = "agent_previous", 1, "session_previous"
	value.AgentEngineVersion, value.AgentProfileVersion = cloudDSHEngineVersion, cloudDSHProfileVersion
	probe := &stoppedRecoveryProbe{startupFailureProbe: &startupFailureProbe{cloudDSHTestTools: &cloudDSHTestTools{}}, priorStopped: true}
	executor.options.Tools = probe
	executor.options.AccountRuntimes.options.Supervisor = spoofingAccountRuntimeSupervisor{executor.options.AccountRuntimes.options.Supervisor}
	if err := executor.ExecuteTask(context.Background(), value); err == nil {
		t.Fatal("untrusted startup failure unexpectedly succeeded")
	}
	if probe.attempts != 0 || probe.paused || instances.generation != 0 || len(models.calls) != 0 ||
		len(probe.calls) != 0 || len(checkpoints.commands) != 0 {
		t.Fatalf("untrusted stage caused a recovery pause or dispatched work: attempts=%d paused=%t agents=%d models=%d tools=%d checkpoints=%d",
			probe.attempts, probe.paused, instances.generation, len(models.calls), len(probe.calls), len(checkpoints.commands))
	}
}
