package app

import (
	"strings"
	"testing"
)

func harnessNextActionTestInput() HarnessNextActionInput {
	return HarnessNextActionInput{
		ProcessedInputWatermark: "watermark-1",
		BudgetReserveAvailable:  true,
		ModelProposedEnd:        true,
		CandidateRef:            "candidate-1",
		Requirements: []HarnessNextActionRequirement{
			{RequirementID: "req-evidence", Status: HarnessRequirementUnmet, SuccessObservation: "regression test passes on the candidate", RemainingGap: "run the regression on the candidate", HasAuthorizedAlternative: true, AlternativePath: "run the regression with the trusted runner"},
			{RequirementID: "req-summary", Status: HarnessRequirementMet, SuccessObservation: "summary drafted", EvidenceRefs: []string{"step-1"}},
		},
	}
}

func TestEvaluateNextActionContinuesWithSpecificGapWhenModelProposesEnd(t *testing.T) {
	decision, err := EvaluateNextAction(harnessNextActionTestInput())
	if err != nil {
		t.Fatalf("EvaluateNextAction: %v", err)
	}
	if decision.Kind != HarnessNextActionContinue {
		t.Fatalf("kind = %q, want continue", decision.Kind)
	}
	if decision.RequirementID != "req-evidence" {
		t.Fatalf("requirement = %q, want req-evidence", decision.RequirementID)
	}
	if !strings.Contains(decision.ExpectedObservation, "regression") {
		t.Fatalf("expected observation = %q, want it to name the specific gap", decision.ExpectedObservation)
	}
	if decision.CandidateRef != "candidate-1" || decision.ObservedThrough != "watermark-1" {
		t.Fatalf("decision did not attach candidate and watermark: %+v", decision)
	}
	if err := decision.Validate(); err != nil {
		t.Fatalf("decision.Validate: %v", err)
	}
}

func TestEvaluateNextActionDeliversVerifiedWorkWhenBudgetIsUnavailable(t *testing.T) {
	input := harnessNextActionTestInput()
	input.BudgetReserveAvailable = false
	decision, err := EvaluateNextAction(input)
	if err != nil {
		t.Fatalf("EvaluateNextAction: %v", err)
	}
	if decision.Kind != HarnessNextActionDeliver || decision.RequirementID != "req-evidence" {
		t.Fatalf("decision = %+v, want deliver the verified work with the unresolved requirement identified", decision)
	}
	if !strings.Contains(decision.Reason, "verified") || !strings.Contains(decision.ExpectedObservation, "regression") {
		t.Fatalf("decision does not preserve the known result and remaining gap: %+v", decision)
	}
}

func TestEvaluateNextActionReusesOriginalDecisionForRepeatedInput(t *testing.T) {
	input := harnessNextActionTestInput()
	first, err := EvaluateNextAction(input)
	if err != nil {
		t.Fatalf("first EvaluateNextAction: %v", err)
	}
	input.PriorDecisions = []HarnessNextActionDecision{first}
	// Even with a different model proposal, the same watermark reuses the
	// original decision instead of re-deciding or adding an attempt.
	input.ModelProposedEnd = false
	second, err := EvaluateNextAction(input)
	if err != nil {
		t.Fatalf("second EvaluateNextAction: %v", err)
	}
	if second != first {
		t.Fatalf("repeated input re-decided: first=%+v second=%+v", first, second)
	}
	if second.AttemptCount != first.AttemptCount {
		t.Fatalf("repeated input changed attempt count: %d -> %d", first.AttemptCount, second.AttemptCount)
	}
}

func TestEvaluateNextActionFailureReceiptSwitchesOnlyWhenSnapshotIsAuthorizedAndVerifiable(t *testing.T) {
	authorized := HarnessFailureReceipt{ToolName: "morde_web_read", CallID: "call-1", ErrorKind: "source_not_visible", DispatchState: "settled", ContentQuality: "unavailable", RequirementID: "req-evidence", TargetSnapshotAuthorized: true, TargetSnapshotVerifiable: true}
	unauthorized := authorized
	unauthorized.TargetSnapshotAuthorized = false
	unauthorized.TargetSnapshotVerifiable = false
	for _, test := range []struct {
		name     string
		receipt  HarnessFailureReceipt
		wantKind HarnessNextActionKind
	}{
		{"authorized verifiable snapshot switches route to gather evidence", authorized, HarnessNextActionSwitch},
		{"unauthorized snapshot does not switch", unauthorized, HarnessNextActionWaitExternal},
	} {
		t.Run(test.name, func(t *testing.T) {
			input := harnessNextActionTestInput()
			// Only the failed requirement is open, so the unauthorized case
			// has no independent item to continue and must wait.
			input.Requirements = input.Requirements[:1]
			input.FailureReceipt = &test.receipt
			input.ModelProposedEnd = false
			decision, err := EvaluateNextAction(input)
			if err != nil {
				t.Fatalf("EvaluateNextAction: %v", err)
			}
			if decision.Kind != test.wantKind {
				t.Fatalf("kind = %q, want %q (decision %+v)", decision.Kind, test.wantKind, decision)
			}
			if test.wantKind == HarnessNextActionSwitch && decision.AlternativePath == "" {
				t.Fatal("switch decision must name the alternative path")
			}
		})
	}
}

func TestEvaluateNextActionUnauthorizedReceiptContinuesIndependentItem(t *testing.T) {
	input := harnessNextActionTestInput()
	input.Requirements = []HarnessNextActionRequirement{
		{RequirementID: "req-blocked", Status: HarnessRequirementUnmet, SuccessObservation: "read the target snapshot", RemainingGap: "read the target snapshot"},
		{RequirementID: "req-independent", Status: HarnessRequirementUnmet, SuccessObservation: "draft the independent summary", RemainingGap: "draft the independent summary", Independent: true},
	}
	input.FailureReceipt = &HarnessFailureReceipt{ToolName: "morde_web_read", CallID: "call-1", ErrorKind: "source_not_visible", DispatchState: "settled", ContentQuality: "unavailable", RequirementID: "req-blocked"}
	input.ModelProposedEnd = false
	decision, err := EvaluateNextAction(input)
	if err != nil {
		t.Fatalf("EvaluateNextAction: %v", err)
	}
	if decision.Kind != HarnessNextActionContinue || decision.RequirementID != "req-independent" {
		t.Fatalf("decision = %+v, want continue on req-independent", decision)
	}
}

func TestEvaluateNextActionDeliversWhenAllRequirementsMet(t *testing.T) {
	input := harnessNextActionTestInput()
	input.Requirements = []HarnessNextActionRequirement{
		{RequirementID: "req-done", Status: HarnessRequirementMet, SuccessObservation: "done", EvidenceRefs: []string{"step-1"}},
	}
	decision, err := EvaluateNextAction(input)
	if err != nil {
		t.Fatalf("EvaluateNextAction: %v", err)
	}
	if decision.Kind != HarnessNextActionDeliver {
		t.Fatalf("kind = %q, want deliver", decision.Kind)
	}
}

func TestEvaluateNextActionConsidersOnlyOpenRequirementsForExternalWait(t *testing.T) {
	input := harnessNextActionTestInput()
	input.Requirements = []HarnessNextActionRequirement{
		{RequirementID: "req-done", Status: HarnessRequirementMet, SuccessObservation: "done", EvidenceRefs: []string{"step-1"}},
		{RequirementID: "req-external", Status: HarnessRequirementBlockedExternal, SuccessObservation: "the external service is ready", RemainingGap: "wait for the external service"},
	}

	decision, err := EvaluateNextAction(input)
	if err != nil {
		t.Fatalf("EvaluateNextAction: %v", err)
	}
	if decision.Kind != HarnessNextActionWaitExternal || decision.RequirementID != "req-external" {
		t.Fatalf("decision = %+v, want wait on the only open external requirement", decision)
	}

	input.Requirements = append(input.Requirements, HarnessNextActionRequirement{
		RequirementID: "req-independent", Status: HarnessRequirementUnmet, SuccessObservation: "draft the independent summary",
		RemainingGap: "draft the independent summary", Independent: true,
	})
	decision, err = EvaluateNextAction(input)
	if err != nil {
		t.Fatalf("EvaluateNextAction with independent item: %v", err)
	}
	if decision.Kind != HarnessNextActionContinue || decision.RequirementID != "req-independent" {
		t.Fatalf("decision = %+v, want continue the independent open requirement", decision)
	}
}

func TestEvaluateNextActionReconcilesUnknownDispatch(t *testing.T) {
	input := harnessNextActionTestInput()
	input.FailureReceipt = &HarnessFailureReceipt{ToolName: "morde_workspace_write", CallID: "call-9", DispatchState: "unknown", RequirementID: "req-evidence"}
	input.ModelProposedEnd = false
	decision, err := EvaluateNextAction(input)
	if err != nil {
		t.Fatalf("EvaluateNextAction: %v", err)
	}
	if decision.Kind != HarnessNextActionReconcile {
		t.Fatalf("kind = %q, want reconcile", decision.Kind)
	}
}

func TestEvaluateNextActionReadOnlyNeverSelectsWriteRequirement(t *testing.T) {
	input := harnessNextActionTestInput()
	input.ReadOnly = true
	input.Requirements = []HarnessNextActionRequirement{
		{RequirementID: "req-write", Status: HarnessRequirementUnmet, SuccessObservation: "write the fix", RemainingGap: "write the fix", RequiresWrite: true},
	}
	decision, err := EvaluateNextAction(input)
	if err != nil {
		t.Fatalf("EvaluateNextAction: %v", err)
	}
	if decision.RequirementID == "req-write" && (decision.Kind == HarnessNextActionContinue || decision.Kind == HarnessNextActionSwitch) {
		t.Fatalf("read-only decision still targets a write requirement: %+v", decision)
	}
}

func TestEvaluateNextActionAsksWhenUserDecisionBlocks(t *testing.T) {
	input := harnessNextActionTestInput()
	input.Requirements = []HarnessNextActionRequirement{
		{RequirementID: "req-choice", Status: HarnessRequirementNeedsUser, SuccessObservation: "user picks a delivery format", RemainingGap: "ask which delivery format"},
	}
	input.ModelProposedEnd = false
	decision, err := EvaluateNextAction(input)
	if err != nil {
		t.Fatalf("EvaluateNextAction: %v", err)
	}
	if decision.Kind != HarnessNextActionAsk || decision.RequirementID != "req-choice" {
		t.Fatalf("decision = %+v, want ask on req-choice", decision)
	}
}

func TestEvaluateNextActionRequiresWatermark(t *testing.T) {
	input := harnessNextActionTestInput()
	input.ProcessedInputWatermark = ""
	if _, err := EvaluateNextAction(input); err == nil {
		t.Fatal("missing processed-input watermark must be rejected")
	}
}

func TestHarnessNextActionInputForBindingListsUncoveredRequirementsAsPending(t *testing.T) {
	resolution := HarnessBindingResolution{
		Binding: HarnessBinding{TaskID: "task_1234567890abcdef", TaskRevision: 1, ContractVersion: 1, PolicyVersion: 1, AuthorizationVersion: 2, State: HarnessBindingStateBound, BindingDigest: strings.Repeat("a", 64)}, EvidenceState: HarnessBindingEvidencePending,
		Requirements: []HarnessBindingRequirement{
			{RequirementID: "req-covered", CoverageState: HarnessBindingRequirementCovered, Statement: "covered", AcceptanceCheckID: "check-1"},
			{RequirementID: "req-open", CoverageState: HarnessBindingRequirementPending, Statement: "needs evidence"},
		},
	}
	input, err := HarnessNextActionInputForBinding(resolution, "watermark-9", "candidate-9")
	if err != nil {
		t.Fatalf("HarnessNextActionInputForBinding: %v", err)
	}
	if len(input.Requirements) != 2 {
		t.Fatalf("requirements = %d, want 2", len(input.Requirements))
	}
	if input.Requirements[1].Status != HarnessRequirementUnmet || input.Requirements[1].RemainingGap == "" {
		t.Fatalf("open requirement was not projected as an unmet gap: %+v", input.Requirements[1])
	}
	items := HarnessPendingVerificationItems(resolution)
	if len(items) != 1 || items[0].RequirementID != "req-open" {
		t.Fatalf("pending verification items = %+v, want only req-open", items)
	}
}
