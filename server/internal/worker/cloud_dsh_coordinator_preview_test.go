package worker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.uber.org/zap"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"
)

type previewCheckpointStore struct {
	coordinatorTestCheckpoints
	err   error
	calls int
}

func TestCoordinatorRecordsSafeLatencyStages(t *testing.T) {
	claim, value := coordinatorTestClaimAndContext()
	identity := cloudDSHCoordinatorIdentity(claim, value)
	from, through := int64(0), int64(0)
	payload := []byte(`{"events":[{"seq":0,"type":"message"}]}`)
	payloadDigest := sha256.Sum256(payload)
	modelRequest := json.RawMessage(`{"synthetic":true}`)
	modelDigest := sha256.Sum256(modelRequest)
	callID, err := app.DSHConversationCoordinatorModelCallID(identity.ConversationID, identity.MessageID, identity.SessionID, through)
	if err != nil {
		t.Fatal(err)
	}
	base := func(kind string) cloudDSHCoordinatorFrame {
		return cloudDSHCoordinatorFrame{Type: kind, Role: "coordinator", ConversationID: identity.ConversationID,
			MessageID: identity.MessageID, OwnerID: identity.OwnerID, ActorID: identity.ActorID, AgentID: identity.AgentID,
			Generation: identity.Generation, AuthorizationVersion: identity.AuthorizationVersion, SessionID: identity.SessionID,
			Purpose: identity.Purpose, OperationID: identity.OperationID}
	}
	checkpoint := base("checkpoint")
	checkpoint.ID, checkpoint.From, checkpoint.Through = "checkpoint-0", &from, &through
	checkpoint.Payload, checkpoint.SHA256 = string(payload), hex.EncodeToString(payloadDigest[:])
	model := base("model")
	model.ID, model.Through, model.Request, model.SHA256 = callID, &through, modelRequest, hex.EncodeToString(modelDigest[:])
	output := `{"action":"reply","reply":"ok"}`
	settled := base("coordinator_settled")
	settled.State, settled.Through, settled.Result = "completed", &through, output
	runtime := &coordinatorTestRuntime{stream: &coordinatorTestStream{frames: []cloudDSHCoordinatorFrame{checkpoint, model, settled}}}
	coordinator := &CloudDSHConversationCoordinator{options: CloudDSHConversationCoordinatorOptions{
		Models:      &coordinatorTestModels{response: app.ModelResponse{Text: output, StopReason: "stop", Usage: app.ModelUsage{Known: true}}},
		Checkpoints: &coordinatorTestCheckpoints{head: app.ConversationCoordinatorCheckpointHead{Through: -1}},
	}, runtimes: &coordinatorTestRuntimeManager{runtime: runtime}}
	exporter := tracetest.NewInMemoryExporter()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })
	ctx, span := provider.Tracer("test").Start(context.Background(), "route")
	ctx = context.WithValue(ctx, conversationRouteDiagnosticKey{}, zap.NewNop())
	if _, err := coordinator.ClassifyConversationRoute(ctx, claim, value); err != nil {
		t.Fatal(err)
	}
	span.End()
	spans := exporter.GetSpans()
	want := []string{"coordinator_checkpoint_checked", "coordinator_runtime_acquired", "coordinator_started", "coordinator_model_started", "coordinator_model_completed"}
	if len(spans) != 1 || len(spans[0].Events) != len(want) {
		t.Fatalf("latency stages missing: %+v", spans)
	}
	for i, event := range spans[0].Events {
		if event.Name != want[i] || len(event.Attributes) != 0 || (i > 0 && event.Time.Before(spans[0].Events[i-1].Time)) {
			t.Fatalf("unsafe or out-of-order latency event %d: %+v", i, event)
		}
	}
}

func (s *previewCheckpointStore) Head(_ context.Context, _ app.ConversationRouteClaim,
	_ app.ConversationCoordinatorIdentity, digest []byte) (app.ConversationCoordinatorCheckpointHead, error) {
	s.calls++
	if s.err != nil {
		return app.ConversationCoordinatorCheckpointHead{}, s.err
	}
	if s.head.Through >= 0 && !bytes.Equal(digest, s.head.ContextDigest) {
		return app.ConversationCoordinatorCheckpointHead{}, domain.NewError(domain.CodeConflict, "checkpoint context changed")
	}
	return s.head, nil
}

func TestCoordinatorPreviewProjectionPreservesCheckpointRecovery(t *testing.T) {
	claim, value := coordinatorTestClaimAndContext()
	value.RequestCandidates = []app.ConversationRouteRequestCandidate{{MessageID: "m7654321", Sequence: 1,
		Content: strings.Repeat("较早的历史任务要求。", 200), RoutingStatus: conversation.RoutingFailed}}
	legacyDigest, err := app.ConversationCoordinatorContextDigest(value)
	if err != nil {
		t.Fatal(err)
	}
	compact := value
	compact.CompactPriorRequestPreviews = true
	compactDigest, err := app.ConversationCoordinatorContextDigest(compact)
	if err != nil || bytes.Equal(compactDigest, legacyDigest) {
		t.Fatalf("test requires distinct valid projections: %v", err)
	}
	wrong := sha256.Sum256([]byte("unrelated authorized context"))
	transient := errors.New("checkpoint storage unavailable")
	for _, tc := range []struct {
		name        string
		head        app.ConversationCoordinatorCheckpointHead
		err         error
		wantCompact bool
		wantDigest  []byte
		wantCalls   int
		wantError   bool
	}{
		{name: "new checkpoint", head: app.ConversationCoordinatorCheckpointHead{Through: -1}, wantCompact: true, wantDigest: compactDigest, wantCalls: 1},
		{name: "legacy checkpoint", head: app.ConversationCoordinatorCheckpointHead{Through: 0, ContextDigest: legacyDigest}, wantDigest: legacyDigest, wantCalls: 1},
		{name: "compact checkpoint", head: app.ConversationCoordinatorCheckpointHead{Through: 0, ContextDigest: compactDigest}, wantCompact: true, wantDigest: compactDigest, wantCalls: 2},
		{name: "changed context", head: app.ConversationCoordinatorCheckpointHead{Through: 0, ContextDigest: wrong[:]}, wantCalls: 2, wantError: true},
		{name: "storage failure", err: transient, wantCalls: 1, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &previewCheckpointStore{coordinatorTestCheckpoints: coordinatorTestCheckpoints{head: tc.head}, err: tc.err}
			coordinator := &CloudDSHConversationCoordinator{options: CloudDSHConversationCoordinatorOptions{Checkpoints: store}}
			result, digest, _, gotErr := coordinator.conversationRouteCheckpoint(context.Background(), claim,
				cloudDSHCoordinatorIdentity(claim, value), value)
			if (gotErr != nil) != tc.wantError || store.calls != tc.wantCalls {
				t.Fatalf("checkpoint recovery err=%v, calls=%d", gotErr, store.calls)
			}
			if !tc.wantError && (result.CompactPriorRequestPreviews != tc.wantCompact || !bytes.Equal(digest, tc.wantDigest)) {
				t.Fatal("checkpoint recovery chose a different model input")
			}
			if tc.err != nil && !errors.Is(gotErr, tc.err) {
				t.Fatalf("storage failure was replaced: %v", gotErr)
			}
		})
	}
}
