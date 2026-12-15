package worker

import (
	"context"
	"strings"

	"morde/server/internal/app"
	"morde/server/internal/domain/task"
)

// cloudDSHHarnessBindingResolver is the optional Tools capability S02
// wires in: the broker resolves the S01 per-revision binding so the Worker
// can project it into the DSH start/resume frame. Tools without it keep
// the previous behaviour.
type cloudDSHHarnessBindingResolver interface {
	HarnessBindingResolution(context.Context, string, int64) (app.HarnessBindingResolution, bool, error)
}

func cloudDSHResolveHarnessBinding(ctx context.Context, tools CloudDSHTools, value task.Task) (app.HarnessBindingResolution, bool) {
	resolver, ok := tools.(cloudDSHHarnessBindingResolver)
	if !ok {
		return app.HarnessBindingResolution{}, false
	}
	resolution, found, err := resolver.HarnessBindingResolution(ctx, value.ID, cloudDSHTaskRevision(value))
	if err != nil || !found || resolution.Validate() != nil {
		return app.HarnessBindingResolution{}, false
	}
	return resolution, true
}

// cloudDSHHarnessBindingFrame builds the harness_binding object for the
// DSH start/resume frame: the binding digest, the capability version, and
// the requirements still awaiting verification. It carries facts only,
// never a pre-filled next action.
func cloudDSHHarnessBindingFrame(resolution app.HarnessBindingResolution, catalogDigest string) map[string]any {
	items := make([]map[string]any, 0, len(resolution.Requirements))
	for _, item := range app.HarnessPendingVerificationItems(resolution) {
		items = append(items, map[string]any{
			"requirement_id":       item.RequirementID,
			"expected_observation": item.ExpectedObservation,
		})
	}
	return map[string]any{
		"binding_digest":        resolution.Binding.BindingDigest,
		"capability_version":    app.HarnessCapabilityVersion,
		"policy_version":        resolution.Binding.PolicyVersion,
		"authorization_version": resolution.Binding.AuthorizationVersion,
		"catalog_digest":        catalogDigest,
		"pending_verification":  items,
	}
}

// cloudDSHNextActionContinuationPrompt renders the pending verification
// items as a trusted resume prompt. It names the gaps and the observations
// that would close them; it does not tell the model which tool or action
// to take next.
func cloudDSHNextActionContinuationPrompt(items []app.HarnessNextActionPendingItem) string {
	if len(items) == 0 {
		return ""
	}
	lines := make([]string, 0, len(items)+2)
	lines = append(lines, "The previous attempt produced a candidate, but these requirements still lack verifiable evidence. Continue the existing task from the last verified checkpoint; do not repeat completed tool actions.")
	for _, item := range items {
		lines = append(lines, "- "+item.RequirementID+": "+item.ExpectedObservation)
	}
	return strings.Join(lines, "\n")
}

// cloudDSHNextActionDecisionForBinding evaluates the next action when the
// model proposes a completed candidate, from the resolved binding alone.
// The watermark is the checkpoint the decision observes, so a repeated
// input with the same checkpoint reuses the same decision.
func cloudDSHNextActionDecisionForBinding(resolution app.HarnessBindingResolution, value task.Task, watermark, candidateRef string) (app.HarnessNextActionDecision, error) {
	input, err := app.HarnessNextActionInputForBinding(resolution, watermark, candidateRef)
	if err != nil {
		return app.HarnessNextActionDecision{}, err
	}
	input.ModelProposedEnd = true
	input.ReadOnly = !app.HarnessBindingAllowsWrite(resolution)
	input.BudgetReserveAvailable = cloudDSHNextActionBudgetReserveAvailable(value)
	return app.EvaluateNextAction(input)
}

// cloudDSHShouldContinueAfterCompletion guards the continue loop at the
// completed_candidate boundary: a continue or switch decision resumes the
// session only when this attempt made checkpoint progress, or when it is
// a fresh attempt. A resume that produced no new checkpoint progress must
// not loop on the same gap; the candidate is delivered instead. The task
// budget still bounds the total number of resumes.
func cloudDSHShouldContinueAfterCompletion(resume bool, resumeThrough, stateThrough int64, decision app.HarnessNextActionDecision) bool {
	if decision.Kind != app.HarnessNextActionContinue && decision.Kind != app.HarnessNextActionSwitch {
		return false
	}
	if !resume {
		return true
	}
	return stateThrough > resumeThrough
}

// cloudDSHNextActionBudgetReserveAvailable is the coarse reserve check
// for the continue decision. It only permits another pass when settled
// model usage is known and the Task still has positive token capacity;
// the model gateway remains authoritative for every call reservation.
func cloudDSHNextActionBudgetReserveAvailable(value task.Task) bool {
	if value.Budget.ModelTokens < 1 || value.Usage.ModelTokens == nil || *value.Usage.ModelTokens < 0 {
		return false
	}
	return *value.Usage.ModelTokens < value.Budget.ModelTokens
}

func cloudDSHAccumulateModelTokenUsage(current int64, known bool, usage app.ModelUsage) (int64, bool) {
	if !known || !usage.Known || usage.InputTokens < 0 || usage.OutputTokens < 0 {
		return current, false
	}
	maxInt64 := int64(^uint64(0) >> 1)
	if usage.InputTokens > maxInt64-usage.OutputTokens {
		return current, false
	}
	used := usage.InputTokens + usage.OutputTokens
	if current < 0 || current > maxInt64-used {
		return current, false
	}
	return current + used, true
}
