package app

import (
	"context"
	"errors"
	"strings"
	"testing"

	"morde/server/internal/domain"
)

type taskSizingPreview struct {
	ModelCallStore
	result ModelTaskBudgetShadowPreview
	input  ModelTaskBudgetShadowPreviewRequest
}

func (p *taskSizingPreview) ReadTaskModelOutputCapacity(_ context.Context, input ModelTaskBudgetShadowPreviewRequest) (ModelTaskBudgetShadowPreview, error) {
	p.input = input
	return p.result, nil
}

func TestTaskModelOutputFitsCapabilityContextAndRemainingQuota(t *testing.T) {
	intPointer := func(v int) *int { return &v }
	request := ModelRequest{MaxOutputTokens: 128_000, Input: []ModelInput{{Type: "message", Role: "user", Text: strings.Repeat("x", 4096)}}}
	endpoint := ModelGatewayEndpoint{ContextWindowTokens: intPointer(150_000), ContextWindowSource: ModelContextWindowOverride,
		MaxOutputTokens: intPointer(96_000), MaxOutputSource: ModelMaxOutputOverride}
	f := ModelTaskFence{OwnerID: "u1234567", InitiatorID: "u1234567"}
	reservation := ModelCallReservation{Task: &f, OwnerID: f.OwnerID, PersonalModel: true}
	s := &ModelGatewayService{}
	got, err := s.fitTaskModelOutput(context.Background(), request, reservation, endpoint)
	if err != nil || got.MaxOutputTokens != 96_000 {
		t.Fatalf("verified model was capped: %d %v", got.MaxOutputTokens, err)
	}
	endpoint.ContextWindowTokens = intPointer(20_000)
	got, err = s.fitTaskModelOutput(context.Background(), request, reservation, endpoint)
	if expected := 18_303; err != nil || got.MaxOutputTokens != expected {
		t.Fatalf("context projection: %d != %d; %v", got.MaxOutputTokens, expected, err)
	}
	balance := int64(7100)
	store := &taskSizingPreview{result: ModelTaskBudgetShadowPreview{TaskOutputLimit: &balance}}
	s.store = store
	got, err = s.fitTaskModelOutput(context.Background(), request, reservation, endpoint)
	if err != nil || got.MaxOutputTokens != 7100 || store.input.InputTokenReservation != modelRequestInputTokenReservation(request) {
		t.Fatalf("Task quota not applied to actual input: %d %v %+v", got.MaxOutputTokens, err, store.input)
	}
	balance = 0
	if _, err = s.fitTaskModelOutput(context.Background(), request, reservation, endpoint); domain.CodeOf(err) != domain.CodeQuotaExceeded {
		t.Fatalf("exhausted budget sent an output request: %v", err)
	}
	var budgetErr *domain.Error
	if !errors.As(err, &budgetErr) || budgetErr.Details["request_input_reserved_tokens"] != modelRequestInputTokenReservation(request) ||
		budgetErr.Details["available_output_tokens"] != int64(0) || budgetErr.Details["minimum_output_tokens"] != int64(1) {
		t.Fatalf("budget denial did not retain its numeric envelope: %v", err)
	}
	balance = 96_000
	endpoint.ContextWindowTokens = intPointer(4096)
	request.Input[0].Text = strings.Repeat("文", 4096)
	if _, err = s.fitTaskModelOutput(context.Background(), request, reservation, endpoint); domain.CodeOf(err) != domain.CodeQuotaExceeded {
		t.Fatalf("exhausted context sent an output request: %v", err)
	}
}

func TestToolEnabledTaskCanUseSmallConfirmedOutputCapacity(t *testing.T) {
	modelOutput := 16_000
	request := ModelRequest{MaxOutputTokens: modelOutput, Tools: []ModelTool{{Name: "morde_web_search"}}}
	endpoint := ModelGatewayEndpoint{MaxOutputTokens: &modelOutput, MaxOutputSource: ModelMaxOutputOverride}
	fence := ModelTaskFence{OwnerID: "u1234567", InitiatorID: "u1234567"}
	limit := int64(500)
	service := &ModelGatewayService{store: &taskSizingPreview{result: ModelTaskBudgetShadowPreview{TaskOutputLimit: &limit}}}
	reservation := ModelCallReservation{Task: &fence, OwnerID: fence.OwnerID, PersonalModel: true}
	got, err := service.fitTaskModelOutput(context.Background(), request, reservation, endpoint)
	if err != nil || got.MaxOutputTokens != 500 {
		t.Fatalf("small but viable output capacity was rejected: cap=%d err=%v", got.MaxOutputTokens, err)
	}

	limit = 499
	if _, err := service.fitTaskModelOutput(context.Background(), request, reservation, endpoint); domain.CodeOf(err) != domain.CodeQuotaExceeded {
		t.Fatalf("capacity below the bounded minimum was allowed: err=%v", err)
	} else {
		var budgetErr *domain.Error
		if !errors.As(err, &budgetErr) || budgetErr.Details["available_output_tokens"] != int64(499) ||
			budgetErr.Details["minimum_output_tokens"] != int64(500) {
			t.Fatalf("small-capacity denial lost its threshold evidence: %v", err)
		}
	}
}

func TestTaskModelOutputKeepsExplicitCeilingAndUnknownCompatibilityBound(t *testing.T) {
	request := ModelRequest{MaxOutputTokens: 60_000}
	s := &ModelGatewayService{}
	got, err := s.fitTaskModelOutput(context.Background(), request, ModelCallReservation{}, ModelGatewayEndpoint{})
	if err != nil || got.MaxOutputTokens != DefaultUnverifiedModelOutputTokens {
		t.Fatalf("unknown output should use fallback: %d %v", got.MaxOutputTokens, err)
	}
	request.MaxOutputTokens = 176
	got, err = s.fitTaskModelOutput(context.Background(), request, ModelCallReservation{}, ModelGatewayEndpoint{})
	if err != nil || got.MaxOutputTokens != 176 {
		t.Fatalf("explicit smaller ceiling lost: %d %v", got.MaxOutputTokens, err)
	}
}

func TestGatewaySavesOnlyConfirmedLocalToolLimitForOneContinuation(t *testing.T) {
	const opening = `{"provider":"morde","model":"p1234567","messages":[{"role":"user","source":{"kind":"user"},"content":[{"type":"text","text":"fix the fixture"}]}`
	const next = `,{"role":"user","source":{"kind":"plugin","plugin":"morde-budget-continuation"},"content":[{"type":"text","text":"trusted continuation"}]}`
	const rest = `],"max_tokens":8192,"tools":[{"name":"file_read","description":"read","parameters":{"type":"object"}}]}`
	for _, tc := range []struct {
		name, extra string
		safe, known bool
		out         int64
		allow, want bool
	}{
		{"first recognized local cutoff", "", true, true, 8192, true, true},
		{"already continued", next, true, true, 8192, true, false},
		{"no durable allowance", "", true, true, 8192, false, false},
		{"possible provider side effect or visible partial", "", false, true, 8192, true, false},
		{"uncertain usage", "", true, false, 8192, true, false},
		{"unconfirmed cap", "", true, true, 8191, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service, store, client, call := taskGatewayFixture(t, []byte(opening+tc.extra+rest), ModelResponse{
				StopReason: "length", ProviderReportedModel: "fixture-model", TruncatedToolCall: true,
				OutputLimitWithoutSideEffects: tc.safe, Usage: ModelUsage{Known: tc.known, InputTokens: 300, OutputTokens: tc.out},
			})
			call.AllowTaskOutputLimitContinuation = tc.allow
			r, err := service.Complete(context.Background(), call)
			if ValidTaskModelOutputLimitContinuation(r) != tc.want || (err == nil) != tc.want || client.calls != 1 || store.settleN != 1 {
				t.Fatalf("pass=%t result=%+v err=%v", tc.want, r, err)
			}
			if tc.want {
				replay, err := service.Complete(context.Background(), call)
				if err != nil || !ValidTaskModelOutputLimitContinuation(replay) || client.calls != 1 || store.settleN != 1 {
					t.Fatalf("lost durable cutoff or replayed call: %+v %v", replay, err)
				}
			}
		})
	}
}

func TestTaskModelGatewaySendsLargeVerifiedOutputAndReservesActualCap(t *testing.T) {
	const raw = `{"provider":"morde","model":"p1234567","messages":[{"role":"user","content":[{"type":"text","text":"report"}]}],"tools":[]}`
	service, store, client, call := taskGatewayFixture(t, []byte(raw), ModelResponse{
		Text: "done", StopReason: "stop", ProviderReportedModel: "fixture", Usage: ModelUsage{Known: true, InputTokens: 99, OutputTokens: 10},
	})
	out, window := 96_000, 150_000
	service.models = &modelGatewayResolverTest{personal: true, maxOutputTokens: &out, contextWindow: &window, contextWindowSource: ModelContextWindowOverride}
	limit := int64(52_000)
	fitting := &taskSizingPreview{ModelCallStore: store, result: ModelTaskBudgetShadowPreview{TaskOutputLimit: &limit}}
	// Complete needs the original recovery/authorization interfaces too.
	service.store = &taskSizingGatewayStore{modelGatewayStoreTest: store, preview: fitting}
	r, err := service.Complete(context.Background(), call)
	if err != nil || r.Text != "done" || client.request.MaxOutputTokens != 52_000 ||
		client.request.Endpoint.VerifiedMaxOutputTokens != 96_000 ||
		store.reservation.ReservedTokens != limit+modelRequestInputTokenReservation(client.request) {
		t.Fatalf("large dynamic request did not reach the provider under its actual hold: cap=%d %v", client.request.MaxOutputTokens, err)
	}
	limit = 0
	if r, err := service.Complete(context.Background(), call); err != nil || r.Text != "done" || client.calls != 1 {
		t.Fatalf("settled call was resized/replayed when quota was exhausted: %v %+v", err, r)
	}
}

type taskSizingGatewayStore struct {
	*modelGatewayStoreTest
	preview *taskSizingPreview
}

func (s *taskSizingGatewayStore) ReadTaskModelOutputCapacity(ctx context.Context, q ModelTaskBudgetShadowPreviewRequest) (ModelTaskBudgetShadowPreview, error) {
	return s.preview.ReadTaskModelOutputCapacity(ctx, q)
}
