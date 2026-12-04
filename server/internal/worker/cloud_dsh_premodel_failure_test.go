package worker

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"morde/server/internal/app"
	"morde/server/internal/domain/task"
	"morde/server/internal/dshguardian"
)

type cloudDSHFailCheckpointSave struct {
	*cloudDSHTestCheckpoints
	err error
}

func (s cloudDSHFailCheckpointSave) Save(context.Context, app.AgentCheckpointCommand) (bool, error) {
	return false, s.err
}

// Exercise real Node IPC and inject failures on two consecutive pre-model
// boundaries. Neither case is allowed to commit a checkpoint or call a model.
func TestCloudDSHPreModelFailureTraceDistinguishesInboxFromCheckpointPersistence(t *testing.T) {
	const privateError = "credential=not-for-telemetry"
	for _, tc := range []struct {
		name  string
		stage cloudDSHPreModelFailureStage
	}{
		{"inbox", cloudDSHPreModelPendingMessages},
		{"checkpoint", cloudDSHPreModelCheckpointPersist},
	} {
		t.Run(tc.name, func(t *testing.T) {
			executor, _, _, checkpoints, models, value := cloudDSHFixture(t)
			export := tracetest.NewInMemoryExporter()
			provider := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.AlwaysSample()), sdktrace.WithSyncer(export))
			t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })
			executor.tracer = provider.Tracer("test/dsh-pre-model")
			if tc.name == "inbox" {
				checkpoints.err = errors.New(privateError)
			} else {
				executor.options.Checkpoints = cloudDSHFailCheckpointSave{checkpoints, errors.New(privateError)}
			}

			err := executor.ExecuteTask(context.Background(), value)
			if err == nil || len(checkpoints.commands) != 0 || len(models.calls) != 0 {
				t.Fatalf("expected failure before persistence and any model call; err present=%t checkpoints=%d models=%d",
					err != nil, len(checkpoints.commands), len(models.calls))
			}
			if err := provider.ForceFlush(context.Background()); err != nil {
				t.Fatal(err)
			}
			wantSpans := map[string]bool{"morde.task.attempt": false, "morde.agent.session": false}
			for _, span := range export.GetSpans() {
				if span.Name == "morde.model.call" {
					t.Fatal("emitted unexpected model call span")
				}
				if _, tracked := wantSpans[span.Name]; tracked {
					for _, attr := range span.Attributes {
						if attr.Key == "morde.failure_code" && attr.Value.AsString() == string(tc.stage) {
							wantSpans[span.Name] = true
						}
						if strings.Contains(attr.Value.String(), privateError) {
							t.Fatal("trace persisted unsanitized error")
						}
					}
					for _, event := range span.Events {
						for _, attr := range event.Attributes {
							if strings.Contains(attr.Value.String(), privateError) {
								t.Fatal("trace event persisted unsanitized error")
							}
						}
					}
				}
			}
			for span, found := range wantSpans {
				if !found {
					t.Errorf("%s did not record the allowlisted stage %s", span, tc.stage)
				}
			}
		})
	}
}

type cloudDSHStartRefusalGuardian struct{ cloudDSHExecutorTestGuardian }

func (*cloudDSHStartRefusalGuardian) ArmTaskProcess(context.Context, dshguardian.TaskProcessGuard) error {
	return errors.New("private test guardian refusal")
}

func TestCloudDSHRecoveredStartRefusalKeepsSafeReasonBeforeAnyDispatch(t *testing.T) {
	executor, _, _, checkpoints, models, value := cloudDSHFixture(t)
	currentRevision := int64(0)
	value.CurrentRevision, value.DesiredRevision = &currentRevision, &currentRevision
	value.AgentInstanceID = "agent_previous"
	value.AgentGeneration = 1
	value.AgentSessionID = "session_previous"
	value.AgentEngineVersion = cloudDSHEngineVersion
	value.AgentProfileVersion = cloudDSHProfileVersion
	// Prior attempt did not reach a checkpoint; the new attempt must still
	// use the real account Runtime and negotiate Task startup.
	executor.options.AccountRuntimes.options.Guardian = &cloudDSHStartRefusalGuardian{}
	store := &cloudDSHRecoveryPauseTaskStore{details: app.TaskDetails{Task: value}}
	broker, err := app.NewCloudDSHToolBroker(store, &app.RuntimeToolExecutor{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	tools := &cloudDSHFailingDefinitionsBroker{CloudDSHToolBroker: broker}
	executor.options.Tools = tools
	err = executor.ExecuteTask(context.Background(), value)
	if err == nil {
		t.Fatal("injected Task start refusal did not stop the attempt")
	}
	if len(models.calls) != 0 || tools.executeCalls != 0 || len(checkpoints.commands) != 0 {
		t.Fatalf("startup refusal dispatched work: model=%d tools=%d checkpoints=%d", len(models.calls), tools.executeCalls, len(checkpoints.commands))
	}
	if len(store.progress) != 1 || store.details.Task.Status != task.StatusWaitingUser {
		t.Fatalf("startup refusal did not produce one durable pause: progress=%d status=%s", len(store.progress), store.details.Task.Status)
	}
	var event struct {
		Detail struct {
			Stage  string `json:"recovery_stage"`
			Reason string `json:"recovery_reason"`
		} `json:"detail"`
	}
	body := store.progress[0].Event.Payload
	if json.Unmarshal(body, &event) != nil || event.Detail.Stage != app.AgentRecoveryStageCloudDSHRun ||
		event.Detail.Reason != app.AgentRecoveryReasonRuntimeStartFailedBeforeDispatch ||
		strings.Contains(string(body), "private test guardian refusal") {
		t.Fatalf("missing bounded pre-dispatch reason: %s", body)
	}
	var startup interface{ RuntimeStartupStage() string }
	if !errors.As(err, &startup) || startup.RuntimeStartupStage() != "task_guardian_arm" {
		t.Fatalf("missing safe Guardian startup stage: %v", err)
	}
}
