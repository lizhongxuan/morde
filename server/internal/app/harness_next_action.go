package app

import (
	"errors"
	"strings"
)

// HarnessNextActionKind is the one next action DSH may take at an actionable
// boundary (design section 6.1). The value is decided by the program from
// open requirements and observed evidence; the model is never handed a
// pre-filled next action.
type HarnessNextActionKind string

const (
	// HarnessNextActionContinue keeps working the same requirement with a
	// specific gap.
	HarnessNextActionContinue HarnessNextActionKind = "continue"
	// HarnessNextActionSwitch changes to an authorized alternative route for
	// the same requirement.
	HarnessNextActionSwitch HarnessNextActionKind = "switch"
	// HarnessNextActionReconcile re-checks the operation ledger before any
	// further dispatch because the last dispatch state is unknown.
	HarnessNextActionReconcile HarnessNextActionKind = "reconcile"
	// HarnessNextActionWaitExternal waits for an external condition or
	// callback; no new work is dispatched for the blocked requirement.
	HarnessNextActionWaitExternal HarnessNextActionKind = "wait_external"
	// HarnessNextActionAsk asks the user for the one decision that changes
	// the outcome.
	HarnessNextActionAsk HarnessNextActionKind = "ask"
	// HarnessNextActionDeliver delivers what is verified so far.
	HarnessNextActionDeliver HarnessNextActionKind = "deliver"
)

// HarnessNextActionRequirementStatus is the state of one requirement at a
// decision boundary, rebuilt from committed Steps, Operations and the
// current revision, never from model prose.
type HarnessNextActionRequirementStatus string

const (
	HarnessRequirementMet             HarnessNextActionRequirementStatus = "met"
	HarnessRequirementUnmet           HarnessNextActionRequirementStatus = "unmet"
	HarnessRequirementBlockedExternal HarnessNextActionRequirementStatus = "blocked_external"
	HarnessRequirementNeedsUser       HarnessNextActionRequirementStatus = "needs_user"
	HarnessRequirementUnknown         HarnessNextActionRequirementStatus = "unknown"
)

// HarnessNextActionRequirement is one open or closed requirement with the
// observation that would prove it and the gap that is still missing.
type HarnessNextActionRequirement struct {
	RequirementID            string
	Status                   HarnessNextActionRequirementStatus
	SuccessObservation       string
	EvidenceRefs             []string
	RemainingGap             string
	RequiresWrite            bool
	HasAuthorizedAlternative bool
	AlternativePath          string
	Independent              bool
}

// HarnessFailureReceipt is the server-decoded failure of one tool call: the
// dispatch state and content quality come from the Broker, not from model
// text. The two fields that decide a route switch are whether the target
// snapshot the call needed is authorized and verifiable.
type HarnessFailureReceipt struct {
	ToolName                 string
	CallID                   string
	ErrorKind                string
	DispatchState            string
	ContentQuality           string
	RequirementID            string
	TargetSnapshotAuthorized bool
	TargetSnapshotVerifiable bool
}

// HarnessNextActionDecision is one recorded decision. ObservedThrough is the
// processed-input watermark the decision was made from: a repeated input
// with the same watermark reuses this decision instead of re-deciding or
// adding an attempt.
type HarnessNextActionDecision struct {
	Kind                HarnessNextActionKind
	RequirementID       string
	CandidateRef        string
	Reason              string
	ExpectedObservation string
	AlternativePath     string
	ObservedThrough     string
	AttemptCount        int
}

// Validate checks a decision is well-formed and never pre-fills a model
// action beyond the one auditable sentence in Reason.
func (d HarnessNextActionDecision) Validate() error {
	switch d.Kind {
	case HarnessNextActionContinue, HarnessNextActionSwitch, HarnessNextActionReconcile,
		HarnessNextActionWaitExternal, HarnessNextActionAsk, HarnessNextActionDeliver:
	default:
		return errors.New("harness next action kind is invalid")
	}
	if strings.TrimSpace(d.Reason) == "" || strings.TrimSpace(d.ObservedThrough) == "" {
		return errors.New("harness next action decision needs a reason and an observed-through watermark")
	}
	if d.AttemptCount < 0 {
		return errors.New("harness next action attempt count is invalid")
	}
	return nil
}

// HarnessNextActionInput is the complete, program-built input to one
// decision. Requirements arrive in priority order.
type HarnessNextActionInput struct {
	Requirements            []HarnessNextActionRequirement
	FailureReceipt          *HarnessFailureReceipt
	ModelProposedEnd        bool
	CandidateRef            string
	ProcessedInputWatermark string
	PriorDecisions          []HarnessNextActionDecision
	BudgetReserveAvailable  bool
	ReadOnly                bool
}

// HarnessNextActionPendingItem is one requirement still awaiting
// verification, carried in the DSH start/resume frame so every round is
// projected with the same gaps.
type HarnessNextActionPendingItem struct {
	RequirementID       string
	ExpectedObservation string
}

// EvaluateNextAction decides the next step after the legality filter, in
// the order of design section 6.2: a repeated input reuses its original
// decision; an unknown dispatch reconciles first; a failure with an
// authorized and verifiable target snapshot switches route; otherwise the
// decision continues an independent item or waits; a model-proposed end
// with an unmet requirement continues with the specific gap; only a
// requirement set with nothing left to do delivers.
func EvaluateNextAction(input HarnessNextActionInput) (HarnessNextActionDecision, error) {
	if strings.TrimSpace(input.ProcessedInputWatermark) == "" {
		return HarnessNextActionDecision{}, errors.New("harness next action needs a processed-input watermark")
	}
	for _, prior := range input.PriorDecisions {
		if prior.ObservedThrough == input.ProcessedInputWatermark {
			if err := prior.Validate(); err != nil {
				return HarnessNextActionDecision{}, err
			}
			return prior, nil
		}
	}
	decision := HarnessNextActionDecision{CandidateRef: input.CandidateRef, ObservedThrough: input.ProcessedInputWatermark, AttemptCount: 1}
	if input.FailureReceipt != nil && input.FailureReceipt.DispatchState == "unknown" {
		decision.Kind = HarnessNextActionReconcile
		decision.RequirementID = input.FailureReceipt.RequirementID
		decision.Reason = "the last dispatch state is unknown; reconcile the operation ledger before dispatching again"
		decision.ExpectedObservation = "the operation ledger settles the dispatched call as executed or never dispatched"
		return decision, nil
	}
	if input.FailureReceipt != nil {
		if failed := findHarnessRequirement(input.Requirements, input.FailureReceipt.RequirementID); failed != nil {
			if input.FailureReceipt.TargetSnapshotAuthorized && input.FailureReceipt.TargetSnapshotVerifiable &&
				failed.HasAuthorizedAlternative && (!input.ReadOnly || !failed.RequiresWrite) {
				decision.Kind = HarnessNextActionSwitch
				decision.RequirementID = failed.RequirementID
				decision.Reason = "the target snapshot is authorized and verifiable and an authorized alternative route exists"
				decision.ExpectedObservation = firstNonEmpty(failed.SuccessObservation, failed.RemainingGap)
				decision.AlternativePath = failed.AlternativePath
				return decision, nil
			}
			if independent := firstHarnessIndependentUnmet(input.Requirements, failed.RequirementID, input.ReadOnly); independent != nil {
				decision.Kind = HarnessNextActionContinue
				decision.RequirementID = independent.RequirementID
				decision.Reason = "the failed target snapshot is not authorized or not verifiable; continue an independent item"
				decision.ExpectedObservation = firstNonEmpty(independent.SuccessObservation, independent.RemainingGap)
				return decision, nil
			}
			decision.Kind = HarnessNextActionWaitExternal
			decision.RequirementID = failed.RequirementID
			decision.Reason = "the failed target snapshot is not authorized or not verifiable and no independent item is open"
			decision.ExpectedObservation = "an authorized and verifiable snapshot for the target becomes available"
			return decision, nil
		}
	}
	for _, requirement := range input.Requirements {
		if requirement.Status == HarnessRequirementNeedsUser {
			decision.Kind = HarnessNextActionAsk
			decision.RequirementID = requirement.RequirementID
			decision.Reason = "only a user decision changes this requirement"
			decision.ExpectedObservation = firstNonEmpty(requirement.SuccessObservation, requirement.RemainingGap)
			return decision, nil
		}
	}
	blockedOnly := true
	hasOpenRequirement := false
	for _, requirement := range input.Requirements {
		if requirement.Status == HarnessRequirementMet {
			continue
		}
		hasOpenRequirement = true
		if requirement.Status != HarnessRequirementBlockedExternal {
			blockedOnly = false
			break
		}
	}
	if hasOpenRequirement && blockedOnly {
		decision.Kind = HarnessNextActionWaitExternal
		for _, requirement := range input.Requirements {
			if requirement.Status != HarnessRequirementBlockedExternal {
				continue
			}
			decision.RequirementID = requirement.RequirementID
			decision.ExpectedObservation = firstNonEmpty(requirement.SuccessObservation, requirement.RemainingGap)
			break
		}
		decision.Reason = "every open requirement waits on an external condition"
		if decision.ExpectedObservation == "" {
			decision.ExpectedObservation = "the external condition becomes ready or its deadline passes"
		}
		return decision, nil
	}
	if open := firstHarnessActionableUnmet(input.Requirements, input.ReadOnly); open != nil {
		if !input.BudgetReserveAvailable {
			decision.Kind = HarnessNextActionDeliver
			decision.RequirementID = open.RequirementID
			decision.Reason = "no budget reserve remains for verification and return reporting; deliver what is verified"
			decision.ExpectedObservation = firstNonEmpty(open.SuccessObservation, open.RemainingGap)
			return decision, nil
		}
		decision.Kind = HarnessNextActionContinue
		decision.RequirementID = open.RequirementID
		if input.ModelProposedEnd {
			decision.Reason = "the model proposed ending but a requirement is still unmet; continue with the specific gap"
		} else {
			decision.Reason = "an unmet requirement has an authorized next step"
		}
		decision.ExpectedObservation = firstNonEmpty(open.RemainingGap, open.SuccessObservation)
		return decision, nil
	}
	for _, requirement := range input.Requirements {
		if requirement.Status == HarnessRequirementUnknown {
			decision.Kind = HarnessNextActionReconcile
			decision.RequirementID = requirement.RequirementID
			decision.Reason = "a requirement has an unknown dispatch state; reconcile before dispatching again"
			decision.ExpectedObservation = "the operation ledger settles the unknown dispatch"
			return decision, nil
		}
	}
	decision.Kind = HarnessNextActionDeliver
	if len(input.Requirements) > 0 {
		decision.RequirementID = input.Requirements[len(input.Requirements)-1].RequirementID
	}
	if input.ReadOnly && hasHarnessUnmetWrite(input.Requirements) {
		decision.Reason = "all authorized work is verified; the remaining write work is outside this read-only revision, so deliver the verified part"
	} else {
		decision.Reason = "every requirement is met or no authorized work remains"
	}
	return decision, nil
}

func findHarnessRequirement(requirements []HarnessNextActionRequirement, id string) *HarnessNextActionRequirement {
	if id == "" {
		return nil
	}
	for index := range requirements {
		if requirements[index].RequirementID == id {
			return &requirements[index]
		}
	}
	return nil
}

func firstHarnessIndependentUnmet(requirements []HarnessNextActionRequirement, excludeID string, readOnly bool) *HarnessNextActionRequirement {
	for index := range requirements {
		requirement := &requirements[index]
		if requirement.RequirementID == excludeID || requirement.Status != HarnessRequirementUnmet || !requirement.Independent {
			continue
		}
		if readOnly && requirement.RequiresWrite {
			continue
		}
		return requirement
	}
	return nil
}

func firstHarnessActionableUnmet(requirements []HarnessNextActionRequirement, readOnly bool) *HarnessNextActionRequirement {
	for index := range requirements {
		requirement := &requirements[index]
		if requirement.Status != HarnessRequirementUnmet {
			continue
		}
		if readOnly && requirement.RequiresWrite {
			continue
		}
		return requirement
	}
	return nil
}

func hasHarnessUnmetWrite(requirements []HarnessNextActionRequirement) bool {
	for _, requirement := range requirements {
		if requirement.Status == HarnessRequirementUnmet && requirement.RequiresWrite {
			return true
		}
	}
	return false
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

// HarnessNextActionInputForBinding projects one resolved binding into the
// decision input: covered requirements are met, uncovered or pending ones
// are unmet gaps, and a blocked binding waits on the external condition
// named in its blocking reason. No model text is consulted.
func HarnessNextActionInputForBinding(resolution HarnessBindingResolution, watermark, candidateRef string) (HarnessNextActionInput, error) {
	if err := resolution.Validate(); err != nil {
		return HarnessNextActionInput{}, err
	}
	input := HarnessNextActionInput{
		ProcessedInputWatermark: watermark,
		CandidateRef:            candidateRef,
		BudgetReserveAvailable:  true,
	}
	for _, requirement := range resolution.Requirements {
		projected := HarnessNextActionRequirement{
			RequirementID:      requirement.RequirementID,
			SuccessObservation: requirement.Statement,
		}
		switch requirement.CoverageState {
		case HarnessBindingRequirementCovered:
			projected.Status = HarnessRequirementMet
			projected.EvidenceRefs = []string{requirement.AcceptanceCheckID}
		default:
			projected.Status = HarnessRequirementUnmet
			projected.RemainingGap = "requirement " + requirement.RequirementID + " lacks verifiable evidence"
		}
		input.Requirements = append(input.Requirements, projected)
	}
	if resolution.Binding.State == HarnessBindingStateBlocked {
		for index := range input.Requirements {
			if input.Requirements[index].Status == HarnessRequirementUnmet {
				input.Requirements[index].Status = HarnessRequirementBlockedExternal
			}
		}
	}
	return input, nil
}

// HarnessPendingVerificationItems lists the requirements of a binding that
// still await verification, in binding order, for the DSH start/resume
// frame. Covered requirements are never listed.
func HarnessPendingVerificationItems(resolution HarnessBindingResolution) []HarnessNextActionPendingItem {
	items := []HarnessNextActionPendingItem{}
	for _, requirement := range resolution.Requirements {
		if requirement.CoverageState == HarnessBindingRequirementCovered {
			continue
		}
		items = append(items, HarnessNextActionPendingItem{
			RequirementID:       requirement.RequirementID,
			ExpectedObservation: "verifiable evidence for requirement " + requirement.RequirementID,
		})
	}
	return items
}
