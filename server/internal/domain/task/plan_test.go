package task

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestPlanValidate(t *testing.T) {
	valid := Plan{TaskRevision: 2, Revision: 1, Goal: "Prepare a report", CostEstimateState: "unknown", Steps: []PlanStep{
		{ID: "collect", Title: "Collect inputs", Status: PlanStepCompleted, Outputs: []string{"source notes"}, CompletionCriteria: []string{"sources are recorded"}},
		{ID: "write", Title: "Write report", DependsOn: []string{"collect"}, Status: PlanStepPending, CompletionCriteria: []string{"report is reviewed"}},
	}}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid plan rejected: %v", err)
	}

	for name, mutate := range map[string]func(*Plan){
		"cycle":                       func(value *Plan) { value.Steps[0].DependsOn = []string{"write"} },
		"missing dependency":          func(value *Plan) { value.Steps[1].DependsOn = []string{"missing"} },
		"duplicate ID":                func(value *Plan) { value.Steps[1].ID = value.Steps[0].ID },
		"known cost without evidence": func(value *Plan) { value.CostEstimateState = "estimated" },
	} {
		t.Run(name, func(t *testing.T) {
			value := valid
			value.Steps = append([]PlanStep(nil), valid.Steps...)
			mutate(&value)
			if err := value.Validate(); err == nil {
				t.Fatal("invalid plan was accepted")
			}
		})
	}
}

func productChangePlanForTest(designReviewOnly bool) *ProductChangePlan {
	return &ProductChangePlan{
		EntryPoint: "Projects > Data table", EntryPointEvidence: ProductChangeEvidenceObserved,
		StateObservations: []ProductChangeStateObservation{
			{State: ProductChangeStateLoading, Summary: "Rows show a loading indicator.", Evidence: ProductChangeEvidenceObserved},
			{State: ProductChangeStateError, Summary: "A retry action appears after a request error.", Evidence: ProductChangeEvidenceInferred},
			{State: ProductChangeStateOriginalEmpty, Summary: "The unfiltered table shows its first-use empty state.", Evidence: ProductChangeEvidenceNotChecked},
			{State: ProductChangeStateFilteredNoMatch, Summary: "A filter with no matches has a distinct empty result.", Evidence: ProductChangeEvidenceObserved},
		},
		ReversibleAssumption: "The empty-state wording can change without changing stored data.",
		ReversalPlan:         "Restore the previous component copy if the wording is unclear.",
		MaterialDecision:     "Keep the first-use empty state separate from filtered no-results.",
		DeliveryImpact:       "Add a distinct no-results state and focused regression coverage.",
		DesignReviewOnly:     &designReviewOnly,
	}
}

func TestPlanProductChangeBoundsStatesAndRoundTrip(t *testing.T) {
	plan := Plan{TaskRevision: 1, Revision: 2, Goal: "Clarify empty states", CostEstimateState: "unknown",
		ProductChange: productChangePlanForTest(false), Steps: []PlanStep{{ID: "review", Title: "Review states", Status: PlanStepPending}}}
	if err := plan.Validate(); err != nil {
		t.Fatalf("valid product change plan rejected: %v", err)
	}
	encoded, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	var decoded Plan
	if err := json.Unmarshal(encoded, &decoded); err != nil || !reflect.DeepEqual(decoded, plan) {
		t.Fatalf("product change plan round-trip differs: decoded=%+v want=%+v err=%v", decoded.ProductChange, plan.ProductChange, err)
	}

	for name, mutate := range map[string]func(*ProductChangePlan){
		"entry point upper bound": func(value *ProductChangePlan) {
			value.EntryPoint = strings.Repeat("x", MaxProductChangeEntryPointBytes+1)
		},
		"entry evidence enum": func(value *ProductChangePlan) { value.EntryPointEvidence = "claimed_by_user" },
		"summary upper bound": func(value *ProductChangePlan) {
			value.StateObservations[0].Summary = strings.Repeat("x", MaxProductChangeTextBytes+1)
		},
		"state enum":        func(value *ProductChangePlan) { value.StateObservations[0].State = "no_data" },
		"evidence enum":     func(value *ProductChangePlan) { value.StateObservations[1].Evidence = "verified_by_server" },
		"duplicate state":   func(value *ProductChangePlan) { value.StateObservations[1].State = ProductChangeStateLoading },
		"incomplete states": func(value *ProductChangePlan) { value.StateObservations = value.StateObservations[:3] },
		"assumption upper bound": func(value *ProductChangePlan) {
			value.ReversibleAssumption = strings.Repeat("x", MaxProductChangeTextBytes+1)
		},
		"missing reversal": func(value *ProductChangePlan) { value.ReversalPlan = "" },
		"reversal upper bound": func(value *ProductChangePlan) {
			value.ReversalPlan = strings.Repeat("x", MaxProductChangeTextBytes+1)
		},
		"decision upper bound": func(value *ProductChangePlan) {
			value.MaterialDecision = strings.Repeat("x", MaxProductChangeTextBytes+1)
		},
		"impact upper bound": func(value *ProductChangePlan) {
			value.DeliveryImpact = strings.Repeat("x", MaxProductChangeTextBytes+1)
		},
		"missing plan mode": func(value *ProductChangePlan) { value.DesignReviewOnly = nil },
	} {
		t.Run(name, func(t *testing.T) {
			invalid := *productChangePlanForTest(false)
			invalid.StateObservations = append([]ProductChangeStateObservation(nil), invalid.StateObservations...)
			mutate(&invalid)
			candidate := plan
			candidate.ProductChange = &invalid
			if err := candidate.Validate(); err == nil {
				t.Fatal("invalid product change plan was accepted")
			}
		})
	}
}

func TestPlanVerificationApplicabilityKeepsLegacyPlansReadable(t *testing.T) {
	check := &PlanVerificationCheck{Kind: PlanVerificationCheckTest, Basis: PlanVerificationCheckRiskSelected,
		Command: "go test ./server/internal/app", CoveragePaths: []string{"server/internal/app"}}
	fix := Plan{TaskRevision: 1, Revision: 1, Goal: "Fix behavior", CostEstimateState: "unknown",
		FixPlan: &FixPlan{}, Steps: []PlanStep{
			{ID: "implement", Title: "Implement fix", Status: PlanStepPending,
				VerificationApplicability: PlanVerificationApplicabilityNotApplicable},
			{ID: "verify", Title: "Run check", Status: PlanStepPending,
				VerificationApplicability: PlanVerificationApplicabilityCheck, VerificationCheck: check},
		}}
	if err := fix.ValidateSubmission(); err != nil {
		t.Fatalf("explicitly classified fix plan rejected: %v", err)
	}

	legacy := fix
	legacy.Steps = append([]PlanStep(nil), fix.Steps...)
	legacy.Steps[0].VerificationApplicability = ""
	legacy.Steps[1].VerificationApplicability = ""
	if err := legacy.Validate(); err != nil {
		t.Fatalf("legacy fix plan was not readable: %v", err)
	}
	if err := legacy.ValidateSubmission(); err == nil {
		t.Fatal("new fix plan submission accepted steps with unknown verification applicability")
	}
}

func TestPlanVerificationApplicabilityMatchesCheckDeclaration(t *testing.T) {
	check := &PlanVerificationCheck{Kind: PlanVerificationCheckTest, Basis: PlanVerificationCheckRiskSelected,
		Command: "go test ./server/internal/app", CoveragePaths: []string{"server/internal/app"}}
	for name, step := range map[string]PlanStep{
		"check requires typed check": {ID: "verify", Title: "Run check", Status: PlanStepPending,
			VerificationApplicability: PlanVerificationApplicabilityCheck},
		"not applicable cannot carry check": {ID: "verify", Title: "Run check", Status: PlanStepPending,
			VerificationApplicability: PlanVerificationApplicabilityNotApplicable, VerificationCheck: check},
		"unknown applicability is invalid": {ID: "verify", Title: "Run check", Status: PlanStepPending,
			VerificationApplicability: "maybe"},
	} {
		t.Run(name, func(t *testing.T) {
			plan := Plan{TaskRevision: 1, Revision: 1, Goal: "Fix behavior", CostEstimateState: "unknown",
				Steps: []PlanStep{step}}
			if err := plan.Validate(); err == nil {
				t.Fatal("inconsistent verification applicability was accepted")
			}
		})
	}
}

func TestPlanVerificationCheckValidation(t *testing.T) {
	workspaceRevision := int64(7)
	validRequired := &PlanVerificationCheck{
		Kind: PlanVerificationCheckTest, Basis: PlanVerificationCheckRequired,
		Command: "go test ./server/internal/app -run TestFix", CoveragePaths: []string{"server/internal/app"},
		RequirementSource: &PlanVerificationRequirementSource{
			Kind: PlanVerificationRequirementUserMessage, MessageID: "m1234567",
			ContentSHA256: strings.Repeat("a", 64),
		},
	}
	validProjectRequired := &PlanVerificationCheck{
		Kind: PlanVerificationCheckLint, Basis: PlanVerificationCheckRequired,
		Command: "golangci-lint run ./server/internal/app", CoveragePaths: []string{"server/internal/app"},
		RequirementSource: &PlanVerificationRequirementSource{
			Kind: PlanVerificationRequirementProjectFile, WorkspacePath: "AGENTS.md", WorkspaceRevision: &workspaceRevision,
			ContentSHA256: strings.Repeat("b", 64),
		},
	}
	validRiskSelected := &PlanVerificationCheck{
		Kind: PlanVerificationCheckTest, Basis: PlanVerificationCheckRiskSelected,
		Command: "go test ./server/internal/app", CoveragePaths: []string{"server/internal/app"},
	}
	for name, check := range map[string]*PlanVerificationCheck{
		"required user message": validRequired,
		"required project file": validProjectRequired,
		"risk selected":         validRiskSelected,
	} {
		t.Run(name, func(t *testing.T) {
			plan := Plan{TaskRevision: 1, Revision: 1, Goal: "Fix behavior", CostEstimateState: "unknown", Steps: []PlanStep{
				{ID: "verify", Title: "Verify change", Status: PlanStepPending, VerificationCheck: check},
			}}
			if err := plan.Validate(); err != nil {
				t.Fatalf("valid verification check rejected: %v", err)
			}
		})
	}

	for name, mutate := range map[string]func(*PlanVerificationCheck){
		"unknown kind":                func(check *PlanVerificationCheck) { check.Kind = "benchmark" },
		"unknown basis":               func(check *PlanVerificationCheck) { check.Basis = "optional" },
		"empty command":               func(check *PlanVerificationCheck) { check.Command = "  " },
		"command too long":            func(check *PlanVerificationCheck) { check.Command = strings.Repeat("x", 1025) },
		"missing coverage":            func(check *PlanVerificationCheck) { check.CoveragePaths = nil },
		"duplicate coverage":          func(check *PlanVerificationCheck) { check.CoveragePaths = []string{"server", "server"} },
		"absolute coverage":           func(check *PlanVerificationCheck) { check.CoveragePaths = []string{"/server"} },
		"escaping coverage":           func(check *PlanVerificationCheck) { check.CoveragePaths = []string{"../server"} },
		"glob coverage":               func(check *PlanVerificationCheck) { check.CoveragePaths = []string{"server/**"} },
		"required missing source":     func(check *PlanVerificationCheck) { check.RequirementSource = nil },
		"risk selected with source":   func(check *PlanVerificationCheck) { check.Basis = PlanVerificationCheckRiskSelected },
		"user source with path":       func(check *PlanVerificationCheck) { check.RequirementSource.WorkspacePath = "AGENTS.md" },
		"user source with bad digest": func(check *PlanVerificationCheck) { check.RequirementSource.ContentSHA256 = strings.Repeat("A", 64) },
	} {
		t.Run(name, func(t *testing.T) {
			check := *validRequired
			check.CoveragePaths = append([]string(nil), validRequired.CoveragePaths...)
			if validRequired.RequirementSource != nil {
				source := *validRequired.RequirementSource
				check.RequirementSource = &source
			}
			mutate(&check)
			plan := Plan{TaskRevision: 1, Revision: 1, Goal: "Fix behavior", CostEstimateState: "unknown", Steps: []PlanStep{
				{ID: "verify", Title: "Verify change", Status: PlanStepPending, VerificationCheck: &check},
			}}
			if err := plan.Validate(); err == nil {
				t.Fatal("invalid verification check was accepted")
			}
		})
	}

	t.Run("project source requires revision and normalized path", func(t *testing.T) {
		for name, mutate := range map[string]func(*PlanVerificationRequirementSource){
			"missing revision": func(source *PlanVerificationRequirementSource) { source.WorkspaceRevision = nil },
			"negative revision": func(source *PlanVerificationRequirementSource) {
				revision := int64(-1)
				source.WorkspaceRevision = &revision
			},
			"traversal path": func(source *PlanVerificationRequirementSource) { source.WorkspacePath = "../AGENTS.md" },
			"missing digest": func(source *PlanVerificationRequirementSource) { source.ContentSHA256 = "" },
		} {
			t.Run(name, func(t *testing.T) {
				check := *validProjectRequired
				source := *validProjectRequired.RequirementSource
				check.RequirementSource = &source
				mutate(check.RequirementSource)
				plan := Plan{TaskRevision: 1, Revision: 1, Goal: "Fix behavior", CostEstimateState: "unknown", Steps: []PlanStep{
					{ID: "verify", Title: "Verify change", Status: PlanStepPending, VerificationCheck: &check},
				}}
				if err := plan.Validate(); err == nil {
					t.Fatal("invalid project requirement source was accepted")
				}
			})
		}
	})
}

func TestPlanSubmissionInputAllowsUnhashedRequirementLocators(t *testing.T) {
	workspaceRevision := int64(9)
	for name, source := range map[string]PlanVerificationRequirementSource{
		"current task input":      {Kind: PlanVerificationRequirementUserMessage, Locator: PlanVerificationRequirementCurrentTaskInputLocator},
		"current task turn input": {Kind: PlanVerificationRequirementUserMessage, Locator: PlanVerificationRequirementCurrentTaskTurnInputLocator},
		"history search result": {Kind: PlanVerificationRequirementUserMessage, Locator: PlanVerificationRequirementHistorySearchResultLocator,
			HistoryResultToken: "signed.history.result.token"},
		"project snapshot locator": {Kind: PlanVerificationRequirementProjectFile, WorkspacePath: "AGENTS.md", WorkspaceRevision: &workspaceRevision},
		"successful task attachment read": {Kind: PlanVerificationRequirementTaskAttachment,
			Locator: PlanVerificationRequirementCurrentTaskAttachmentReadLocator, AttachmentID: "pa_0123456789abcdef0123456789abcdef"},
	} {
		t.Run(name, func(t *testing.T) {
			check := &PlanVerificationCheck{Kind: PlanVerificationCheckTest, Basis: PlanVerificationCheckRequired,
				Command: "go test ./...", CoveragePaths: []string{"server"}, RequirementSource: &source}
			plan := Plan{TaskRevision: 1, Revision: 1, Goal: "Fix behavior", CostEstimateState: "unknown",
				FixPlan: &FixPlan{}, Steps: []PlanStep{{ID: "verify", Title: "Verify behavior", Status: PlanStepPending,
					VerificationApplicability: PlanVerificationApplicabilityCheck, VerificationCheck: check}}}
			if err := plan.ValidateSubmissionInput(); err != nil {
				t.Fatalf("valid locator form rejected: %v", err)
			}
			if err := plan.ValidateSubmission(); err == nil {
				t.Fatal("unresolved source locator was accepted as a persisted submission")
			}
			if source.Locator == PlanVerificationRequirementHistorySearchResultLocator && source.HistoryResultToken != "signed.history.result.token" {
				t.Fatal("input validation mutated the caller's history source token")
			}
		})
	}

	for name, mutate := range map[string]func(*PlanVerificationRequirementSource){
		"current locator with message ID": func(source *PlanVerificationRequirementSource) { source.MessageID = "m1234567" },
		"unknown locator":                 func(source *PlanVerificationRequirementSource) { source.Locator = "latest_message" },
		"raw user message ID": func(source *PlanVerificationRequirementSource) {
			source.Locator, source.MessageID = "", "m1234567"
		},
		"history locator without token": func(source *PlanVerificationRequirementSource) {
			source.Locator = PlanVerificationRequirementHistorySearchResultLocator
		},
		"history locator with raw message ID": func(source *PlanVerificationRequirementSource) {
			source.Locator, source.HistoryResultToken, source.MessageID =
				PlanVerificationRequirementHistorySearchResultLocator, "signed.history.result.token", "m1234567"
		},
		"history token too long": func(source *PlanVerificationRequirementSource) {
			source.Locator, source.HistoryResultToken = PlanVerificationRequirementHistorySearchResultLocator,
				strings.Repeat("x", PlanVerificationRequirementHistoryResultTokenMaxBytes+1)
		},
		"turn locator with message ID": func(source *PlanVerificationRequirementSource) {
			source.Locator, source.MessageID = PlanVerificationRequirementCurrentTaskTurnInputLocator, "m1234567"
		},
		"turn locator with Workspace path": func(source *PlanVerificationRequirementSource) {
			source.Locator, source.WorkspacePath = PlanVerificationRequirementCurrentTaskTurnInputLocator, "AGENTS.md"
		},
		"turn locator with Workspace revision": func(source *PlanVerificationRequirementSource) {
			revision := int64(9)
			source.Locator, source.WorkspaceRevision = PlanVerificationRequirementCurrentTaskTurnInputLocator, &revision
		},
		"turn locator with digest": func(source *PlanVerificationRequirementSource) {
			source.Locator, source.ContentSHA256 = PlanVerificationRequirementCurrentTaskTurnInputLocator, strings.Repeat("a", 64)
		},
		"user message with Workspace path": func(source *PlanVerificationRequirementSource) { source.WorkspacePath = "AGENTS.md" },
		"malformed optional digest":        func(source *PlanVerificationRequirementSource) { source.ContentSHA256 = "not-a-digest" },
	} {
		t.Run("reject "+name, func(t *testing.T) {
			source := PlanVerificationRequirementSource{Kind: PlanVerificationRequirementUserMessage,
				Locator: PlanVerificationRequirementCurrentTaskInputLocator}
			mutate(&source)
			plan := Plan{TaskRevision: 1, Revision: 1, Goal: "Fix behavior", CostEstimateState: "unknown",
				Steps: []PlanStep{{ID: "verify", Title: "Verify behavior", Status: PlanStepPending,
					VerificationCheck: &PlanVerificationCheck{Kind: PlanVerificationCheckTest, Basis: PlanVerificationCheckRequired,
						Command: "go test ./...", CoveragePaths: []string{"server"}, RequirementSource: &source}}}}
			if err := plan.ValidateSubmissionInput(); err == nil {
				t.Fatal("invalid locator form was accepted")
			}
		})
	}

	t.Run("canonical server-resolved source validates", func(t *testing.T) {
		plan := Plan{TaskRevision: 1, Revision: 1, Goal: "Fix behavior", CostEstimateState: "unknown", FixPlan: &FixPlan{},
			Steps: []PlanStep{{ID: "verify", Title: "Verify behavior", Status: PlanStepPending,
				VerificationApplicability: PlanVerificationApplicabilityCheck, VerificationCheck: &PlanVerificationCheck{
					Kind: PlanVerificationCheckTest, Basis: PlanVerificationCheckRequired, Command: "go test ./...", CoveragePaths: []string{"server"},
					RequirementSource: &PlanVerificationRequirementSource{Kind: PlanVerificationRequirementUserMessage,
						MessageID: "m1234567", ContentSHA256: strings.Repeat("a", 64)},
				}}}}
		if err := plan.ValidateSubmission(); err != nil {
			t.Fatalf("canonical server-resolved plan rejected: %v", err)
		}
	})
}

func TestPlanTaskAttachmentRequirementSourceValidation(t *testing.T) {
	attachmentID := "pa_0123456789abcdef0123456789abcdef"
	page := 3
	input := PlanVerificationRequirementSource{Kind: PlanVerificationRequirementTaskAttachment,
		Locator: PlanVerificationRequirementCurrentTaskAttachmentReadLocator, AttachmentID: attachmentID, AttachmentPage: &page}
	plan := Plan{TaskRevision: 1, Revision: 1, Goal: "Check design input", CostEstimateState: "unknown", FixPlan: &FixPlan{},
		Steps: []PlanStep{{ID: "verify", Title: "Verify the design requirement", Status: PlanStepPending,
			VerificationApplicability: PlanVerificationApplicabilityCheck,
			VerificationCheck: &PlanVerificationCheck{Kind: PlanVerificationCheckTest, Basis: PlanVerificationCheckRequired,
				Command: "go test ./...", CoveragePaths: []string{"server"}, RequirementSource: &input}}}}
	if err := plan.ValidateSubmissionInput(); err != nil {
		t.Fatalf("valid attachment source locator rejected: %v", err)
	}
	if err := plan.ValidateSubmission(); err == nil {
		t.Fatal("unresolved attachment locator was accepted as a persisted plan")
	}

	canonical := PlanVerificationRequirementSource{Kind: PlanVerificationRequirementTaskAttachment,
		AttachmentID: attachmentID, AttachmentPage: &page, ParentAttachmentID: "pca_1123456789abcdef0123456789abcdef",
		ReadCallID: "read-design-page-3", ContentSHA256: strings.Repeat("a", 64)}
	check := *plan.Steps[0].VerificationCheck
	check.RequirementSource = &canonical
	plan.Steps[0].VerificationCheck = &check
	if err := plan.Validate(); err != nil {
		t.Fatalf("valid canonical attachment source rejected: %v", err)
	}

	for name, mutate := range map[string]func(*PlanVerificationRequirementSource){
		"untrusted digest":  func(source *PlanVerificationRequirementSource) { source.ContentSHA256 = strings.Repeat("A", 64) },
		"missing read call": func(source *PlanVerificationRequirementSource) { source.ReadCallID = "" },
		"invalid parent ID": func(source *PlanVerificationRequirementSource) {
			source.ParentAttachmentID = "pa_1123456789abcdef0123456789abcdef"
		},
		"page out of range": func(source *PlanVerificationRequirementSource) {
			value := MaxPlanVerificationAttachmentPage + 1
			source.AttachmentPage = &value
		},
	} {
		t.Run("reject canonical "+name, func(t *testing.T) {
			source := canonical
			mutate(&source)
			badPlan := plan
			badPlan.Steps = append([]PlanStep(nil), plan.Steps...)
			badCheck := *plan.Steps[0].VerificationCheck
			badCheck.RequirementSource = &source
			badPlan.Steps[0].VerificationCheck = &badCheck
			if err := badPlan.Validate(); err == nil {
				t.Fatal("invalid canonical attachment source was accepted")
			}
		})
	}
}

func TestPlanRequirementManifestInputAndCanonicalDigest(t *testing.T) {
	source := PlanVerificationRequirementSource{Kind: PlanVerificationRequirementUserMessage,
		MessageID: "m1234567", ContentSHA256: strings.Repeat("a", 64)}
	obligation := PlanVerificationObligation{Statement: "Run the complete test suite", Kind: PlanVerificationCheckTest,
		ScopeMode: PlanVerificationScopeFullSuite, CoveragePaths: []string{"."}, Source: source}
	id, err := obligation.CanonicalID()
	if err != nil {
		t.Fatalf("canonical obligation ID: %v", err)
	}
	obligation.ID = PlanVerificationRequirementID(id)
	check := &PlanVerificationCheck{Kind: PlanVerificationCheckTest, Basis: PlanVerificationCheckRequired,
		Command: "go test ./...", ScopeMode: PlanVerificationScopeFullSuite, CoveragePaths: []string{"."},
		RequirementIDs: []PlanVerificationRequirementID{obligation.ID}}
	plan := Plan{TaskRevision: 4, Revision: 2, Goal: "Fix behavior", CostEstimateState: "unknown", FixPlan: &FixPlan{},
		RequirementManifest: &PlanVerificationRequirementManifest{Version: 1, Obligations: []PlanVerificationObligation{obligation}},
		Steps: []PlanStep{{ID: "verify-suite", Title: "Run complete suite", Status: PlanStepPending,
			VerificationApplicability: PlanVerificationApplicabilityCheck, VerificationCheck: check}}}
	digest, err := plan.RequirementManifestDigest()
	if err != nil {
		t.Fatalf("compute requirement manifest digest: %v", err)
	}
	plan.RequirementManifest.Digest = digest
	if err := plan.ValidateSubmission(); err != nil {
		t.Fatalf("canonical requirement plan rejected: %v", err)
	}

	reordered := plan
	reordered.RequirementManifest = &PlanVerificationRequirementManifest{Version: 1, Digest: strings.Repeat("0", 64),
		Obligations: append([]PlanVerificationObligation(nil), plan.RequirementManifest.Obligations...)}
	reorderedDigest, err := reordered.RequirementManifestDigest()
	if err != nil || reorderedDigest != digest {
		t.Fatalf("manifest digest depends on stored digest/order: %q %v, want %q", reorderedDigest, err, digest)
	}
	revised := plan
	revised.Revision++
	revisedDigest, err := revised.RequirementManifestDigest()
	if err != nil || revisedDigest == digest {
		t.Fatalf("manifest digest did not bind PlanRevision: %q %v", revisedDigest, err)
	}
	if _, err := (Plan{TaskRevision: 4, Revision: 2}).RequirementManifestDigest(); err == nil {
		t.Fatal("missing requirement manifest produced a digest")
	}
}

func TestPlanRequirementManifestRejectsMissingOrOrphanMappingAndScopeMismatch(t *testing.T) {
	source := PlanVerificationRequirementSource{Kind: PlanVerificationRequirementUserMessage,
		MessageID: "m1234567", ContentSHA256: strings.Repeat("a", 64)}
	obligation := PlanVerificationObligation{Statement: "Run the complete test suite", Kind: PlanVerificationCheckTest,
		ScopeMode: PlanVerificationScopeFullSuite, CoveragePaths: []string{"."}, Source: source}
	id, err := obligation.CanonicalID()
	if err != nil {
		t.Fatal(err)
	}
	obligation.ID = PlanVerificationRequirementID(id)
	base := Plan{TaskRevision: 1, Revision: 1, Goal: "Fix behavior", CostEstimateState: "unknown", FixPlan: &FixPlan{},
		RequirementManifest: &PlanVerificationRequirementManifest{Version: 1, Obligations: []PlanVerificationObligation{obligation}},
		Steps: []PlanStep{{ID: "verify-suite", Title: "Run suite", Status: PlanStepPending,
			VerificationApplicability: PlanVerificationApplicabilityCheck, VerificationCheck: &PlanVerificationCheck{
				Kind: PlanVerificationCheckTest, Basis: PlanVerificationCheckRequired, Command: "go test ./...",
				ScopeMode: PlanVerificationScopeFullSuite, CoveragePaths: []string{"."},
				RequirementIDs: []PlanVerificationRequirementID{obligation.ID},
			}}}}
	digest, err := base.RequirementManifestDigest()
	if err != nil {
		t.Fatal(err)
	}
	base.RequirementManifest.Digest = digest
	if err := base.ValidateSubmission(); err != nil {
		t.Fatalf("valid full-suite mapping rejected: %v", err)
	}

	for name, mutate := range map[string]func(*Plan){
		"missing mapping": func(plan *Plan) { plan.Steps[0].VerificationCheck.RequirementIDs = nil },
		"orphan mapping": func(plan *Plan) {
			plan.Steps[0].VerificationCheck.RequirementIDs = []PlanVerificationRequirementID{PlanVerificationRequirementID("rq_" + strings.Repeat("b", 64))}
		},
		"targeted cannot satisfy full suite": func(plan *Plan) {
			plan.Steps[0].VerificationCheck.ScopeMode = PlanVerificationScopeTargeted
			plan.Steps[0].VerificationCheck.CoveragePaths = []string{"server"}
			plan.Steps[0].VerificationCheck.Selectors = []string{"TestFix"}
		},
	} {
		t.Run(name, func(t *testing.T) {
			value := base
			value.RequirementManifest = &PlanVerificationRequirementManifest{Version: base.RequirementManifest.Version,
				Digest: base.RequirementManifest.Digest, Obligations: append([]PlanVerificationObligation(nil), base.RequirementManifest.Obligations...)}
			value.Steps = append([]PlanStep(nil), base.Steps...)
			check := *base.Steps[0].VerificationCheck
			check.RequirementIDs = append([]PlanVerificationRequirementID(nil), check.RequirementIDs...)
			value.Steps[0].VerificationCheck = &check
			mutate(&value)
			if err := value.ValidateSubmission(); err == nil {
				t.Fatal("invalid obligation mapping was accepted")
			}
		})
	}
}

func TestPlanRequirementManifestInputUsesLocalRefsAndRejectsModelIdentity(t *testing.T) {
	workspaceRevision := int64(7)
	inputSource := PlanVerificationRequirementSource{Kind: PlanVerificationRequirementProjectFile,
		WorkspacePath: "AGENTS.md", WorkspaceRevision: &workspaceRevision}
	obligation := PlanVerificationObligation{Ref: "req1", Statement: "Run lint on the project instructions",
		Kind: PlanVerificationCheckLint, ScopeMode: PlanVerificationScopeTargeted, CoveragePaths: []string{"AGENTS.md"}, Source: inputSource}
	plan := Plan{TaskRevision: 1, Revision: 1, Goal: "Fix behavior", CostEstimateState: "unknown", FixPlan: &FixPlan{},
		RequirementManifest: &PlanVerificationRequirementManifest{Version: 1, Obligations: []PlanVerificationObligation{obligation}},
		Steps: []PlanStep{{ID: "verify-lint", Title: "Run lint", Status: PlanStepPending,
			VerificationApplicability: PlanVerificationApplicabilityCheck, VerificationCheck: &PlanVerificationCheck{
				Kind: PlanVerificationCheckLint, Basis: PlanVerificationCheckRequired, Command: "lint AGENTS.md",
				ScopeMode: PlanVerificationScopeTargeted, CoveragePaths: []string{"AGENTS.md"},
				RequirementIDs: []PlanVerificationRequirementID{"req1"},
			}}}}
	if err := plan.ValidateSubmissionInput(); err != nil {
		t.Fatalf("valid local-ref manifest input rejected: %v", err)
	}
	if err := plan.ValidateSubmission(); err == nil {
		t.Fatal("unresolved manifest input was accepted as persisted plan")
	}

	for name, mutate := range map[string]func(*Plan){
		"forged manifest digest": func(value *Plan) { value.RequirementManifest.Digest = strings.Repeat("a", 64) },
		"forged obligation ID": func(value *Plan) {
			value.RequirementManifest.Obligations[0].ID = PlanVerificationRequirementID("rq_" + strings.Repeat("b", 64))
		},
	} {
		t.Run(name, func(t *testing.T) {
			value := plan
			manifest := *plan.RequirementManifest
			manifest.Obligations = append([]PlanVerificationObligation(nil), plan.RequirementManifest.Obligations...)
			value.RequirementManifest = &manifest
			mutate(&value)
			if err := value.ValidateSubmissionInput(); err == nil {
				t.Fatal("model-supplied manifest identity was accepted without App canonicalization")
			}
		})
	}
}

func TestPlanRequirementRebaseValidatesAllActions(t *testing.T) {
	base, priorID, currentID := planWithRequirementRebaseFixture(t)
	for _, test := range []struct {
		name       string
		action     PlanRequirementRebaseAction
		currentIDs []PlanVerificationRequirementID
	}{
		{name: "preserve", action: PlanRequirementRebasePreserve, currentIDs: []PlanVerificationRequirementID{currentID}},
		{name: "reverify", action: PlanRequirementRebaseReverify, currentIDs: []PlanVerificationRequirementID{currentID}},
		{name: "redo", action: PlanRequirementRebaseRedo, currentIDs: []PlanVerificationRequirementID{currentID}},
		{name: "remove", action: PlanRequirementRebaseRemove, currentIDs: []PlanVerificationRequirementID{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			plan := clonePlanWithRequirementRebase(base)
			plan.RequirementRebase.Dispositions = []PlanRequirementRebaseDisposition{{
				PriorRequirementID: priorID, Action: test.action,
				CurrentRequirementIDs: append([]PlanVerificationRequirementID(nil), test.currentIDs...),
			}}
			if err := plan.Validate(); err != nil {
				t.Fatalf("valid %s rebase rejected: %v", test.name, err)
			}
		})
	}
}

func TestPlanRequirementRedoOfSameObligationNeedsNoConfirmation(t *testing.T) {
	base, _, currentID := planWithRequirementRebaseFixture(t)
	disposition := PlanRequirementRebaseDisposition{PriorRequirementID: currentID, Action: PlanRequirementRebaseRedo,
		CurrentRequirementIDs: []PlanVerificationRequirementID{currentID}}
	base.RequirementRebase.Dispositions = []PlanRequirementRebaseDisposition{disposition}
	if err := base.Validate(); err != nil || disposition.NeedsConfirmation() {
		t.Fatalf("redo of the identical canonical obligation must remain valid without confirmation: %v", err)
	}
}

func TestPlanRequirementRebaseRejectsInvalidMappings(t *testing.T) {
	base, priorID, currentID := planWithRequirementRebaseFixture(t)
	mutations := map[string]func(*Plan){
		"unsupported version":           func(plan *Plan) { plan.RequirementRebase.Version = 2 },
		"prior revision is current":     func(plan *Plan) { plan.RequirementRebase.PriorTaskRevision = plan.TaskRevision },
		"prior plan revision invalid":   func(plan *Plan) { plan.RequirementRebase.PriorPlanRevision = 0 },
		"invalid prior manifest digest": func(plan *Plan) { plan.RequirementRebase.PriorManifestSHA256 = "bad" },
		"invalid prior requirement ID": func(plan *Plan) {
			plan.RequirementRebase.Dispositions[0].PriorRequirementID = "rq_bad"
		},
		"duplicate prior requirement ID": func(plan *Plan) {
			plan.RequirementRebase.Dispositions = append(plan.RequirementRebase.Dispositions,
				PlanRequirementRebaseDisposition{PriorRequirementID: priorID, Action: PlanRequirementRebaseRemove,
					CurrentRequirementIDs: []PlanVerificationRequirementID{}})
		},
		"invalid current requirement ID": func(plan *Plan) {
			plan.RequirementRebase.Dispositions[0].CurrentRequirementIDs = []PlanVerificationRequirementID{"rq_bad"}
		},
		"duplicate current requirement ID": func(plan *Plan) {
			plan.RequirementRebase.Dispositions[0].CurrentRequirementIDs = []PlanVerificationRequirementID{currentID, currentID}
		},
		"unknown current requirement ID": func(plan *Plan) {
			plan.RequirementRebase.Dispositions[0].CurrentRequirementIDs = []PlanVerificationRequirementID{
				PlanVerificationRequirementID("rq_" + strings.Repeat("b", 64)),
			}
		},
		"removed requirement has target": func(plan *Plan) {
			plan.RequirementRebase.Dispositions[0].Action = PlanRequirementRebaseRemove
		},
		"active disposition has no target": func(plan *Plan) {
			plan.RequirementRebase.Dispositions[0].CurrentRequirementIDs = []PlanVerificationRequirementID{}
		},
		"unknown action": func(plan *Plan) { plan.RequirementRebase.Dispositions[0].Action = "carry" },
		"too many dispositions": func(plan *Plan) {
			plan.RequirementRebase.Dispositions = make([]PlanRequirementRebaseDisposition, MaxPlanRequirementRebaseItems+1)
		},
		"rebase without current manifest": func(plan *Plan) { plan.RequirementManifest = nil },
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			plan := clonePlanWithRequirementRebase(base)
			plan.RequirementRebase.Dispositions = []PlanRequirementRebaseDisposition{{
				PriorRequirementID: priorID, Action: PlanRequirementRebaseReverify,
				CurrentRequirementIDs: []PlanVerificationRequirementID{currentID},
			}}
			mutate(&plan)
			if err := plan.Validate(); err == nil {
				t.Fatal("invalid requirement rebase was accepted")
			}
		})
	}
}

func planWithRequirementRebaseFixture(t *testing.T) (Plan, PlanVerificationRequirementID, PlanVerificationRequirementID) {
	t.Helper()
	current := PlanVerificationObligation{Statement: "Run the complete test suite", Kind: PlanVerificationCheckTest,
		ScopeMode: PlanVerificationScopeFullSuite, CoveragePaths: []string{"."},
		Source: PlanVerificationRequirementSource{Kind: PlanVerificationRequirementUserMessage,
			MessageID: "m1234567", ContentSHA256: strings.Repeat("a", 64)}}
	id, err := current.CanonicalID()
	if err != nil {
		t.Fatalf("canonical current requirement ID: %v", err)
	}
	current.ID = PlanVerificationRequirementID(id)
	plan := Plan{TaskRevision: 2, Revision: 1, Goal: "Fix behavior", CostEstimateState: "unknown",
		RequirementManifest: &PlanVerificationRequirementManifest{Version: 1, Obligations: []PlanVerificationObligation{current}},
		RequirementRebase: &PlanRequirementRebase{Version: 1, PriorTaskRevision: 1, PriorPlanRevision: 3,
			PriorManifestSHA256: strings.Repeat("b", 64), Dispositions: []PlanRequirementRebaseDisposition{}},
		Steps: []PlanStep{{ID: "verify", Title: "Run complete test suite", Status: PlanStepPending,
			VerificationApplicability: PlanVerificationApplicabilityCheck,
			VerificationCheck: &PlanVerificationCheck{Kind: PlanVerificationCheckTest, Basis: PlanVerificationCheckRequired,
				Command: "go test ./...", ScopeMode: PlanVerificationScopeFullSuite, CoveragePaths: []string{"."},
				RequirementIDs: []PlanVerificationRequirementID{current.ID}}}}}
	digest, err := plan.RequirementManifestDigest()
	if err != nil {
		t.Fatalf("compute current manifest digest: %v", err)
	}
	plan.RequirementManifest.Digest = digest
	priorID := PlanVerificationRequirementID("rq_" + strings.Repeat("c", 64))
	return plan, priorID, current.ID
}

func clonePlanWithRequirementRebase(value Plan) Plan {
	clone := value
	if value.RequirementManifest != nil {
		manifest := *value.RequirementManifest
		manifest.Obligations = append([]PlanVerificationObligation(nil), value.RequirementManifest.Obligations...)
		clone.RequirementManifest = &manifest
	}
	clone.Steps = append([]PlanStep(nil), value.Steps...)
	if value.Steps[0].VerificationCheck != nil {
		check := *value.Steps[0].VerificationCheck
		check.RequirementIDs = append([]PlanVerificationRequirementID(nil), check.RequirementIDs...)
		clone.Steps[0].VerificationCheck = &check
	}
	if value.RequirementRebase != nil {
		rebase := *value.RequirementRebase
		rebase.Dispositions = append([]PlanRequirementRebaseDisposition(nil), value.RequirementRebase.Dispositions...)
		clone.RequirementRebase = &rebase
	}
	return clone
}

func TestPlanVerificationWorkingDirectoryValidationAndLegacyEncoding(t *testing.T) {
	check := PlanVerificationCheck{Kind: PlanVerificationCheckBuild, Basis: PlanVerificationCheckRiskSelected,
		Command: "go build ./...", CoveragePaths: []string{"server"}}
	plan := Plan{TaskRevision: 1, Revision: 1, Goal: "Build", CostEstimateState: "unknown",
		Steps: []PlanStep{{ID: "build", Title: "Build", Status: PlanStepPending, VerificationCheck: &check}}}
	for _, cwd := range []string{"", ".", "server", "web/portal", "space name/project"} {
		t.Run("valid "+cwd, func(t *testing.T) {
			check.WorkingDirectory = cwd
			if err := plan.Validate(); err != nil {
				t.Fatalf("canonical directory %q rejected: %v", cwd, err)
			}
		})
	}
	for _, cwd := range []string{"/server", "../server", "./server", "server/../other", "server//other", "server/", `server\other`, "server\x00", "server\x01", "server\nother", "CON", strings.Repeat("a", 513)} {
		t.Run("invalid "+cwd, func(t *testing.T) {
			check.WorkingDirectory = cwd
			if err := plan.Validate(); err == nil {
				t.Fatalf("invalid directory %q accepted", cwd)
			}
		})
	}
	check.WorkingDirectory = ""
	encoded, err := json.Marshal(check)
	if err != nil {
		t.Fatal(err)
	}
	if string(encoded) != `{"kind":"build","basis":"risk_selected","command":"go build ./...","coverage_paths":["server"]}` {
		t.Fatalf("legacy root JSON identity changed: %s", encoded)
	}
	var legacy PlanVerificationCheck
	if err := json.Unmarshal(encoded, &legacy); err != nil || legacy.WorkingDirectory != "" {
		t.Fatalf("legacy root plan did not round-trip: %+v, %v", legacy, err)
	}
}
