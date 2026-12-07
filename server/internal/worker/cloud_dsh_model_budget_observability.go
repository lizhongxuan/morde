package worker

import (
	"errors"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"morde/server/internal/app"
	"morde/server/internal/domain"
)

// cloudDSHModelBudgetDenialAttributes keeps only bounded numeric capacity
// facts from a rejected reservation. It deliberately drops the error text and
// provider/account identifiers.
func cloudDSHModelBudgetDenialAttributes(err error) []attribute.KeyValue {
	var modelErr *domain.Error
	if !errors.As(err, &modelErr) || modelErr == nil || modelErr.Code != domain.CodeQuotaExceeded {
		return nil
	}
	reason, ok := modelErr.Details["reason"].(string)
	if !ok || (reason != app.TaskModelBudgetStageMinimumReason && reason != "context_window_below_stage_minimum") {
		return nil
	}
	attributes := []attribute.KeyValue{
		attribute.String("morde.budget.stage", "model_call_reservation"),
		attribute.String("morde.budget.outcome", "denied"),
		attribute.String("morde.budget.block_reason", reason),
	}
	for _, key := range []string{
		"request_input_reserved_tokens", "available_output_tokens", "minimum_output_tokens",
		"task_output_capacity_tokens", "account_output_capacity_tokens", "project_output_capacity_tokens",
		"context_window_tokens", "context_input_estimate_tokens", "context_safety_margin_tokens",
	} {
		if tokens, ok := modelErr.Details[key].(int64); ok && tokens >= 0 {
			attributes = append(attributes, attribute.Int64("morde.budget."+key, tokens))
		}
	}
	if values, ok := modelErr.Details["limiting_dimensions"].([]string); ok {
		allowed := make([]string, 0, min(len(values), 4))
		for _, value := range values {
			switch value {
			case "task", "account", "project", "model_or_context":
				allowed = append(allowed, value)
			}
			if len(allowed) == 4 {
				break
			}
		}
		if len(allowed) > 0 {
			attributes = append(attributes, attribute.StringSlice("morde.budget.limiting_dimensions", allowed))
		}
	}
	return attributes
}

func cloudDSHRecordModelBudgetDenial(span trace.Span, err error) {
	if span == nil || !span.IsRecording() {
		return
	}
	if attributes := cloudDSHModelBudgetDenialAttributes(err); len(attributes) != 0 {
		span.AddEvent("model_budget_stage_denied", trace.WithAttributes(attributes...))
	}
}
