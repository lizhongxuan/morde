package worker

import (
	"strings"
	"testing"

	"go.opentelemetry.io/otel/attribute"

	"morde/server/internal/app"
	"morde/server/internal/domain"
)

func TestCloudDSHModelBudgetDenialAttributesAreBoundedAndSafe(t *testing.T) {
	err := domain.NewError(domain.CodeQuotaExceeded, "provider secret should never reach diagnostics")
	err.Details["reason"] = app.TaskModelBudgetStageMinimumReason
	err.Details["request_input_reserved_tokens"] = int64(12000)
	err.Details["available_output_tokens"] = int64(12)
	err.Details["minimum_output_tokens"] = int64(64)
	err.Details["account_output_capacity_tokens"] = int64(12)
	err.Details["limiting_dimensions"] = []string{"account", "secret_dimension"}
	err.Details["provider_key"] = "secret"

	attributes := cloudDSHModelBudgetDenialAttributes(err)
	if len(attributes) != 8 {
		t.Fatalf("budget denial diagnostic fields = %d, want bounded stage and four numeric/one scoped values: %+v", len(attributes), attributes)
	}
	values := make(map[string]any, len(attributes))
	for _, item := range attributes {
		values[string(item.Key)] = item.Value.AsInterface()
	}
	if values["morde.budget.available_output_tokens"] != int64(12) ||
		values["morde.budget.minimum_output_tokens"] != int64(64) ||
		!strings.Contains(strings.Join(values["morde.budget.limiting_dimensions"].([]string), ","), "account") {
		t.Fatalf("budget denial did not preserve its safe capacity cause: %+v", values)
	}
	if strings.Contains(strings.Join(attributeStrings(attributes), " "), "secret") {
		t.Fatalf("provider text or unknown dimension reached local diagnostics: %+v", attributes)
	}

	wrongCode := domain.NewError(domain.CodeUpstreamError, "private")
	wrongCode.Details["reason"] = app.TaskModelBudgetStageMinimumReason
	if got := cloudDSHModelBudgetDenialAttributes(wrongCode); got != nil {
		t.Fatalf("non-quota error produced budget diagnostics: %+v", got)
	}
}

func attributeStrings(values []attribute.KeyValue) []string {
	result := make([]string, 0, len(values))
	for _, value := range values {
		result = append(result, value.Value.String())
	}
	return result
}
