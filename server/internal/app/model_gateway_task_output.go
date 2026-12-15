package app

import (
	"context"

	"morde/server/internal/domain"
	"morde/server/internal/domain/project"
)

// ModelTaskOutputCapacityReader reads headroom for live sizing. It deliberately
// does not couple live admission to shadow sampling or observation failures.
type ModelTaskOutputCapacityReader interface {
	ReadTaskModelOutputCapacity(context.Context, ModelTaskBudgetShadowPreviewRequest) (ModelTaskBudgetShadowPreview, error)
}

// fitTaskModelOutput uses the explicit requested output or model ceiling, then
// fits this projection to the actual context and remaining quotas. Snapshot
// reads never authorize dispatch: the reservation path rechecks the budget
// and all request fences before a provider can be contacted.
func (s *ModelGatewayService) fitTaskModelOutput(ctx context.Context, request ModelRequest, reservation ModelCallReservation, endpoint ModelGatewayEndpoint) (ModelRequest, error) {
	limit, minimum, input, err := taskModelStaticOutputLimit(request, endpoint)
	if err != nil {
		return ModelRequest{}, err
	}
	staticLimit := limit
	limitingDimensions := make([]string, 0, 3)
	capacityDetails := make(map[string]int64, 3)
	if reader, ok := s.store.(ModelTaskOutputCapacityReader); ok {
		var rate *project.RateSnapshot
		if reservation.ProjectID != "" && !reservation.PersonalModel {
			resolved, err := s.projectBudget.projectRateSnapshot(ctx, reservation.ModelID)
			if err != nil {
				return ModelRequest{}, err
			}
			rate = &resolved
		}
		preview, err := reader.ReadTaskModelOutputCapacity(ctx, ModelTaskBudgetShadowPreviewRequest{
			Fence: *reservation.Task, OwnerID: reservation.OwnerID, ModelID: reservation.ModelID,
			ProviderEndpoint: reservation.ProviderEndpoint, ProviderModel: reservation.ProviderModel,
			ConnectionVersion: reservation.ConnectionVersion, ProjectID: reservation.ProjectID,
			PersonalModel: reservation.PersonalModel, InputTokenReservation: input, ProjectRate: rate,
		})
		if err != nil {
			return ModelRequest{}, err
		}
		// Unknown dimensions still go through the existing hard reservation.
		// A nil preview is neither a budget grant nor a reason to invent a cap.
		for _, dimension := range []struct {
			name      string
			available *int64
		}{{"task", preview.TaskOutputLimit}, {"account", preview.AccountOutputLimit}, {"project", preview.ProjectOutputLimit}} {
			if dimension.available == nil || *dimension.available < 0 {
				continue
			}
			capacityDetails[dimension.name+"_output_capacity_tokens"] = *dimension.available
			limit = min(limit, *dimension.available)
		}
		for _, dimension := range []struct {
			name      string
			available *int64
		}{{"task", preview.TaskOutputLimit}, {"account", preview.AccountOutputLimit}, {"project", preview.ProjectOutputLimit}} {
			if dimension.available != nil && *dimension.available == limit && *dimension.available <= staticLimit {
				limitingDimensions = append(limitingDimensions, dimension.name)
			}
		}
	}
	if limit < minimum {
		err := domain.NewError(domain.CodeQuotaExceeded, "available model quota cannot support the minimum output for this request")
		err.Details["reason"] = TaskModelBudgetStageMinimumReason
		err.Details["request_input_reserved_tokens"] = input
		err.Details["available_output_tokens"] = limit
		err.Details["minimum_output_tokens"] = minimum
		if len(limitingDimensions) == 0 {
			limitingDimensions = append(limitingDimensions, "model_or_context")
		}
		err.Details["limiting_dimensions"] = limitingDimensions
		for name, tokens := range capacityDetails {
			err.Details[name] = tokens
		}
		return ModelRequest{}, err
	}
	request.MaxOutputTokens = int(limit)
	return request, nil
}

func taskModelStaticOutputLimit(request ModelRequest, endpoint ModelGatewayEndpoint) (limit, minimum, input int64, err error) {
	limit = int64(request.MaxOutputTokens)
	verifiedOutput := verifiedGatewayOutputCapacity(endpoint)
	if verifiedOutput > 0 {
		limit = min(limit, int64(verifiedOutput))
	} else {
		limit = min(limit, DefaultUnverifiedModelOutputTokens)
	}
	input = modelRequestInputTokenReservation(request)
	minimum = int64(1)
	if verifiedOutput > 0 && len(request.Tools) != 0 {
		// Keep a small floor so a tool-enabled turn can still emit a concise
		// answer when account/project capacity is nearly exhausted. The normal
		// cap remains unchanged; hard quota reservation still decides whether
		// the provider call can be dispatched.
		minimum = min(limit, max(16, min(512, int64(verifiedOutput)/32)))
	}
	if request.ReasoningEffort == "max" && isFirstPartyGPT6Luna(endpoint.Endpoint) {
		minimum = max(minimum, maxGPT6LunaReasoningTokens)
	}
	if endpoint.ContextWindowTokens != nil && *endpoint.ContextWindowTokens >= 4096 &&
		*endpoint.ContextWindowTokens <= MaxModelContextWindowTokens && supportedAdaptiveContextWindowSource(endpoint.ContextWindowSource) {
		// Context occupancy uses the same CJK-aware estimate as routing;
		// the separate quota hold remains the conservative byte count.
		window := int64(*endpoint.ContextWindowTokens)
		headroom := min(int64(4096), max(int64(128), window/32))
		limit = min(limit, window-estimateGenerationContextInput(request)-headroom)
		if limit < minimum {
			err := domain.NewError(domain.CodeQuotaExceeded, "model context has insufficient output capacity for this request")
			err.Details["reason"] = "context_window_below_stage_minimum"
			err.Details["available_output_tokens"] = limit
			err.Details["minimum_output_tokens"] = minimum
			err.Details["request_input_reserved_tokens"] = input
			err.Details["context_window_tokens"] = window
			err.Details["context_input_estimate_tokens"] = estimateGenerationContextInput(request)
			err.Details["context_safety_margin_tokens"] = headroom
			return 0, 0, 0, err
		}
	}
	if limit < minimum {
		rejection := domain.NewError(domain.CodeQuotaExceeded, "configured model output cannot support the minimum for this request")
		rejection.Details["reason"] = TaskModelBudgetStageMinimumReason
		rejection.Details["available_output_tokens"] = limit
		rejection.Details["minimum_output_tokens"] = minimum
		rejection.Details["request_input_reserved_tokens"] = input
		return 0, 0, 0, rejection
	}
	return limit, minimum, input, nil
}

// ModelAccountOutputCapacityReader sizes uncached direct chat calls without
// making the read a substitute for the existing hard reservation.
type ModelAccountOutputCapacityReader interface {
	ReadModelAccountOutputCapacity(context.Context, string, int64) (*int64, error)
}

func (s *ModelGatewayService) fitChatModelOutput(ctx context.Context, request ModelRequest, r ModelCallReservation, endpoint ModelGatewayEndpoint) (int64, error) {
	limit, minimum, input, err := taskModelStaticOutputLimit(request, endpoint)
	if err != nil {
		return 0, err
	}
	if reader, ok := s.store.(ModelAccountOutputCapacityReader); ok && !r.PersonalModel {
		available, err := reader.ReadModelAccountOutputCapacity(ctx, r.OwnerID, input)
		if err != nil {
			return 0, err
		}
		if available != nil {
			limit = min(limit, *available)
		}
	}
	if limit < minimum {
		err := domain.NewError(domain.CodeQuotaExceeded, "available account quota cannot support the minimum output for this request")
		err.Details["reason"] = TaskModelBudgetStageMinimumReason
		return 0, err
	}
	return limit, nil
}

// estimateGenerationContextInput prices the exact request surface, including
// reasoning and tool arguments that may be injected on the next provider call.
func estimateGenerationContextInput(request ModelRequest) int64 {
	total := conversationRouteTextTokenEstimate(request.Instructions) + 32
	for _, row := range request.Input {
		total += conversationRouteTextTokenEstimate(row.Text) + conversationRouteTextTokenEstimate(row.Arguments) +
			conversationRouteTextTokenEstimate(row.Output) + int64(len(row.Images))*agentImageTokenReserve + 16
		for _, part := range row.Parts {
			total += conversationRouteTextTokenEstimate(part.Text) + 4
			if part.Image != nil {
				total += agentImageTokenReserve
			}
		}
	}
	for _, tool := range request.Tools {
		total += conversationRouteTextTokenEstimate(tool.Name) + conversationRouteTextTokenEstimate(tool.Description) +
			conversationRouteTextTokenEstimate(string(tool.Parameters)) + 16
	}
	return total
}
