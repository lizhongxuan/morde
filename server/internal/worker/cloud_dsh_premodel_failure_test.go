package worker

import (
	"context"
	"errors"
	"strings"
	"testing"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"morde/server/internal/app"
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
						if strings.Contains(attr.Value.Emit(), privateError) {
							t.Fatal("trace persisted unsanitized error")
						}
					}
					for _, event := range span.Events {
						for _, attr := range event.Attributes {
							if strings.Contains(attr.Value.Emit(), privateError) {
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
