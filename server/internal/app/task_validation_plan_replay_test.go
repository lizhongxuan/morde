package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"morde/server/internal/domain/task"
)

func TestEvaluateTaskValidationPlanReplayUsesTypedChecksAndWorkspaceSnapshot(t *testing.T) {
	check := task.PlanVerificationCheck{Kind: task.PlanVerificationCheckTest, Basis: task.PlanVerificationCheckRiskSelected,
		Command: "go test ./...", CoveragePaths: []string{"server"}}
	plan := task.Plan{TaskRevision: 4, Revision: 2, Goal: "Fix the bug", CostEstimateState: "unknown",
		FixPlan: &task.FixPlan{}, Steps: []task.PlanStep{
			{ID: "implement", Title: "Implement fix", Status: task.PlanStepCompleted,
				VerificationApplicability: task.PlanVerificationApplicabilityNotApplicable},
			{ID: "verify-unit", Title: "Verify unit tests", Status: task.PlanStepCompleted,
				VerificationApplicability: task.PlanVerificationApplicabilityCheck, VerificationCheck: &check},
			{ID: "verify-integration", Title: "Verify integration tests", Status: task.PlanStepCompleted,
				VerificationApplicability: task.PlanVerificationApplicabilityCheck, VerificationCheck: &check},
		}}
	if err := plan.Validate(); err != nil {
		t.Fatalf("fixture plan is invalid: %v", err)
	}
	first := taskValidationReplayCheckFixture(plan, "verify-unit", check, 1)
	second := taskValidationReplayCheckFixture(plan, "verify-integration", check, 2)
	evidence := &TaskValidationReplayEvidence{RequirementSetVerified: true, FinalWorkspaceSnapshotVerified: true,
		PlanRevision: plan.Revision,
		Checks:       []TaskValidationReplayCheckEvidence{first, second}}
	evidence.FinalWorkspaceSnapshotProof = taskValidationFinalWorkspaceProofFixture(first)
	if got := EvaluateTaskValidationPlanReplay(plan, evidence); got != TaskValidationReplayPass {
		t.Fatalf("same-snapshot passing checks state = %q, want pass", got)
	}

	failed := second
	failed.Status, failed.ExitCode = TaskValidationReplayFail, 1
	evidence.Checks[1] = failed
	if got := EvaluateTaskValidationPlanReplay(plan, evidence); got != TaskValidationReplayFail {
		t.Fatalf("verified failing check state = %q, want fail", got)
	}

	evidence.Checks[1] = second
	evidence.Checks[1].WorkspaceSnapshotSHA256After = strings.Repeat("d", 64)
	if got := EvaluateTaskValidationPlanReplay(plan, evidence); got != TaskValidationReplayPending {
		t.Fatalf("changed workspace during check state = %q, want pending", got)
	}

	failed.WorkspaceSnapshotSHA256After = strings.Repeat("d", 64)
	evidence.Checks[1] = failed
	if got := EvaluateTaskValidationPlanReplay(plan, evidence); got != TaskValidationReplayPending {
		t.Fatalf("failed check that changed the Workspace state = %q, want pending", got)
	}

	evidence.Checks[1] = second
	evidence.Checks[1].WorkspaceViewID = "v" + strings.Repeat("e", 64)
	if got := EvaluateTaskValidationPlanReplay(plan, evidence); got != TaskValidationReplayPending {
		t.Fatalf("checks from different Workspace views state = %q, want pending", got)
	}
}

func TestEvaluateTaskValidationPlanReplayDoesNotAttributeFailureToAnotherCandidate(t *testing.T) {
	check := task.PlanVerificationCheck{Kind: task.PlanVerificationCheckTest, Basis: task.PlanVerificationCheckRiskSelected,
		Command: "go test ./...", CoveragePaths: []string{"server"}}
	plan := task.Plan{TaskRevision: 4, Revision: 2, Goal: "Fix the bug", CostEstimateState: "unknown",
		FixPlan: &task.FixPlan{}, Steps: []task.PlanStep{{ID: "verify", Title: "Verify", Status: task.PlanStepCompleted,
			VerificationApplicability: task.PlanVerificationApplicabilityCheck, VerificationCheck: &check}}}
	current := taskValidationReplayCheckFixture(plan, "verify", check, 2)
	staleFailure := current
	staleFailure.Status, staleFailure.ExitCode = TaskValidationReplayFail, 1
	staleFailure.WorkspaceSnapshotSHA256Before, staleFailure.WorkspaceSnapshotSHA256After = strings.Repeat("a", 64), strings.Repeat("a", 64)
	evidence := &TaskValidationReplayEvidence{PlanRevision: plan.Revision, FinalWorkspaceSnapshotProof: taskValidationFinalWorkspaceProofFixture(current),
		Checks: []TaskValidationReplayCheckEvidence{staleFailure}}
	if got := EvaluateTaskValidationPlanReplay(plan, evidence); got != TaskValidationReplayPending {
		t.Fatalf("old candidate's failed check attributed to current candidate: got %q, want pending", got)
	}
	current.Status, current.ExitCode = TaskValidationReplayFail, 1
	evidence.Checks[0] = current
	if got := EvaluateTaskValidationPlanReplay(plan, evidence); got != TaskValidationReplayFail {
		t.Fatalf("current candidate's verified failure = %q, want fail", got)
	}
	for name, mutate := range map[string]func(*TaskValidationReplayCheckEvidence){
		"task":       func(fact *TaskValidationReplayCheckEvidence) { fact.TaskID = "q7654321" },
		"host":       func(fact *TaskValidationReplayCheckEvidence) { fact.HostID = "h7654321" },
		"runtime":    func(fact *TaskValidationReplayCheckEvidence) { fact.HostRuntimeGeneration++ },
		"workspace":  func(fact *TaskValidationReplayCheckEvidence) { fact.WorkspaceID = "w7654321" },
		"binding":    func(fact *TaskValidationReplayCheckEvidence) { fact.WorkspaceBindingVersion++ },
		"checkpoint": func(fact *TaskValidationReplayCheckEvidence) { fact.WorkspaceCheckpointRevision++ },
		"view":       func(fact *TaskValidationReplayCheckEvidence) { fact.WorkspaceViewID = "v" + strings.Repeat("d", 64) },
		"input":      func(fact *TaskValidationReplayCheckEvidence) { fact.InputRevision++ },
		"snapshot changed": func(fact *TaskValidationReplayCheckEvidence) {
			fact.WorkspaceSnapshotSHA256After = strings.Repeat("d", 64)
		},
	} {
		t.Run(name, func(t *testing.T) {
			fact := current
			mutate(&fact)
			candidateEvidence := *evidence
			candidateEvidence.Checks = []TaskValidationReplayCheckEvidence{fact}
			if got := EvaluateTaskValidationPlanReplay(plan, &candidateEvidence); got != TaskValidationReplayPending {
				t.Fatalf("failure with different %s = %q, want pending", name, got)
			}
		})
	}
}

func TestEvaluateTaskValidationPlanReplayRequiresChecksForCurrentCandidateAndDefinition(t *testing.T) {
	check := task.PlanVerificationCheck{Kind: task.PlanVerificationCheckTest, Basis: task.PlanVerificationCheckRiskSelected,
		Command: "go test ./...", CoveragePaths: []string{"server"}}
	plan := task.Plan{TaskRevision: 4, Revision: 2, Goal: "Fix the bug", CostEstimateState: "unknown",
		FixPlan: &task.FixPlan{}, Steps: []task.PlanStep{
			{ID: "unit", Title: "Unit tests", Status: task.PlanStepCompleted,
				VerificationApplicability: task.PlanVerificationApplicabilityCheck, VerificationCheck: &check},
			{ID: "integration", Title: "Integration tests", Status: task.PlanStepCompleted,
				VerificationApplicability: task.PlanVerificationApplicabilityCheck, VerificationCheck: &check},
		}}
	a1 := taskValidationReplayCheckFixture(plan, "unit", check, 1)
	a2 := taskValidationReplayCheckFixture(plan, "integration", check, 2)
	a2.OperationID = "o7654321"
	evidence := &TaskValidationReplayEvidence{PlanRevision: plan.Revision, RequirementSetVerified: true,
		FinalWorkspaceSnapshotVerified: true, FinalWorkspaceSnapshotProof: taskValidationFinalWorkspaceProofFixture(a1),
		Checks: []TaskValidationReplayCheckEvidence{a1, a2}}
	if got := EvaluateTaskValidationPlanReplay(plan, evidence); got != TaskValidationReplayPass {
		t.Fatalf("candidate A complete checks = %q, want pass", got)
	}
	b1, b2 := a1, a2
	b1.OperationID, b2.OperationID = "o2345678", "o3456789"
	b1.RunSequence, b2.RunSequence = 3, 4
	b1.WorkspaceSnapshotSHA256Before, b1.WorkspaceSnapshotSHA256After = strings.Repeat("e", 64), strings.Repeat("e", 64)
	b2.WorkspaceSnapshotSHA256Before, b2.WorkspaceSnapshotSHA256After = strings.Repeat("e", 64), strings.Repeat("e", 64)
	evidence.FinalWorkspaceSnapshotProof = taskValidationFinalWorkspaceProofFixture(b1)
	if got := EvaluateTaskValidationPlanReplay(plan, evidence); got != TaskValidationReplayPending {
		t.Fatalf("candidate A results against candidate B = %q, want pending", got)
	}
	evidence.Checks[0] = b1
	if got := EvaluateTaskValidationPlanReplay(plan, evidence); got != TaskValidationReplayPending {
		t.Fatalf("candidate B partial checks = %q, want pending", got)
	}
	evidence.Checks[1] = b2
	if got := EvaluateTaskValidationPlanReplay(plan, evidence); got != TaskValidationReplayPass {
		t.Fatalf("candidate B complete checks = %q, want pass", got)
	}
	changedCheck := check
	changedCheck.Command = "go test -race ./..."
	changedPlan := plan
	changedPlan.Steps = append([]task.PlanStep(nil), plan.Steps...)
	changedPlan.Steps[0].VerificationCheck = &changedCheck
	if got := EvaluateTaskValidationPlanReplay(changedPlan, evidence); got != TaskValidationReplayPending {
		t.Fatalf("changed check definition with old results = %q, want pending", got)
	}
}

func TestEvaluateTaskValidationPlanReplayAcceptsPublishedCandidateFromCheckedBase(t *testing.T) {
	check := task.PlanVerificationCheck{Kind: task.PlanVerificationCheckTest, Basis: task.PlanVerificationCheckRiskSelected,
		Command: "go test ./...", CoveragePaths: []string{"server"}}
	plan := task.Plan{TaskRevision: 4, Revision: 2, Goal: "Fix the bug", CostEstimateState: "unknown",
		FixPlan: &task.FixPlan{}, Steps: []task.PlanStep{
			{ID: "unit", Title: "Unit tests", Status: task.PlanStepCompleted,
				VerificationApplicability: task.PlanVerificationApplicabilityCheck, VerificationCheck: &check},
			{ID: "integration", Title: "Integration tests", Status: task.PlanStepCompleted,
				VerificationApplicability: task.PlanVerificationApplicabilityCheck, VerificationCheck: &check},
		}}
	beforePublication := taskValidationReplayCheckFixture(plan, "unit", check, 1)
	afterPublication := taskValidationReplayCheckFixture(plan, "integration", check, 2)
	afterPublication.OperationID = "o7654321"
	afterPublication.WorkspaceCheckpointRevision++
	proof := taskValidationFinalWorkspaceProofFixture(afterPublication)
	evidence := &TaskValidationReplayEvidence{PlanRevision: plan.Revision, RequirementSetVerified: true,
		FinalWorkspaceSnapshotVerified: true, FinalWorkspaceSnapshotProof: proof,
		Checks: []TaskValidationReplayCheckEvidence{beforePublication, afterPublication}}
	if got := EvaluateTaskValidationPlanReplay(plan, evidence); got != TaskValidationReplayPass {
		t.Fatalf("same published content checked before and after publication = %q, want pass", got)
	}
	evidence.Checks[0].CandidatePublicationVerified = false
	if got := EvaluateTaskValidationPlanReplay(plan, evidence); got != TaskValidationReplayPending {
		t.Fatalf("unverified pre-publication check = %q, want pending", got)
	}
	evidence.Checks[0].CandidatePublicationVerified = true
	evidence.Checks[1].CandidatePublicationVerified = false
	if got := EvaluateTaskValidationPlanReplay(plan, evidence); got != TaskValidationReplayPending {
		t.Fatalf("unverified published-check identity = %q, want pending", got)
	}
	evidence.Checks[1].CandidatePublicationVerified = true
	evidence.Checks[0].WorkspaceSnapshotSHA256Before, evidence.Checks[0].WorkspaceSnapshotSHA256After = strings.Repeat("a", 64), strings.Repeat("a", 64)
	if got := EvaluateTaskValidationPlanReplay(plan, evidence); got != TaskValidationReplayPending {
		t.Fatalf("old candidate content with publication marker = %q, want pending", got)
	}
	evidence.Checks[0] = beforePublication
	evidence.Checks[0].Status, evidence.Checks[0].ExitCode = TaskValidationReplayFail, 1
	if got := EvaluateTaskValidationPlanReplay(plan, evidence); got != TaskValidationReplayFail {
		t.Fatalf("failure on checked published content = %q, want fail", got)
	}
	evidence.Checks[0].CandidatePublicationVerified = false
	if got := EvaluateTaskValidationPlanReplay(plan, evidence); got != TaskValidationReplayPending {
		t.Fatalf("unverified failure = %q, want pending", got)
	}
}

func TestTaskValidationCandidatePublicationMarkerIsNotSerialized(t *testing.T) {
	fact := TaskValidationReplayCheckEvidence{CandidatePublicationVerified: true}
	encoded, err := json.Marshal(fact)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "CandidatePublicationVerified") || strings.Contains(string(encoded), "candidate_publication_verified") {
		t.Fatal("server-only candidate publication marker was serialized")
	}
	var supplied TaskValidationReplayCheckEvidence
	if err := json.Unmarshal([]byte(`{"CandidatePublicationVerified":true,"candidate_publication_verified":true}`), &supplied); err != nil {
		t.Fatal(err)
	}
	if supplied.CandidatePublicationVerified {
		t.Fatal("caller supplied candidate publication marker was accepted")
	}
}

func TestEvaluateTaskValidationRedGreenPairRequiresBoundBaselineAndFinalCandidate(t *testing.T) {
	pair := taskValidationRedGreenPairFixture(t)
	if got := EvaluateTaskValidationRedGreenPair(pair); got != TaskValidationRedGreenPairRedToGreen {
		t.Fatalf("verified fixed regression pair = %q, want red_to_green", got)
	}

	stillFailing := pair
	stillFailing.Candidate.ExitCode = 1
	stillFailing.Candidate.PassedTests = 1
	stillFailing.Candidate.FailedTests = 1
	stillFailing.Candidate.PassedTestEvents = 1
	stillFailing.Candidate.FailedTestEvents = 1
	stillFailing.Candidate.FailureSignatureSHA256 = strings.Repeat("e", 64)
	sealTaskValidationRegressionRun(t, &stillFailing.Candidate)
	if got := EvaluateTaskValidationRedGreenPair(stillFailing); got != TaskValidationRedGreenPairStillFails {
		t.Fatalf("verified candidate failure = %q, want still_failing", got)
	}
}

func TestEvaluateTaskValidationRedGreenPairKeepsUnboundOrAmbiguousRunsPending(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*TaskValidationRedGreenPairEvidence)
		seal   bool
	}{
		{name: "different task revision", mutate: func(pair *TaskValidationRedGreenPairEvidence) {
			pair.Candidate.TaskRevision++
		}, seal: true},
		{name: "different check", mutate: func(pair *TaskValidationRedGreenPairEvidence) {
			pair.Candidate.CheckID = "other-check"
		}, seal: true},
		{name: "different requirement", mutate: func(pair *TaskValidationRedGreenPairEvidence) {
			pair.Candidate.RequirementID = "rq_" + strings.Repeat("e", 64)
		}, seal: true},
		{name: "different Issue baseline receipt", mutate: func(pair *TaskValidationRedGreenPairEvidence) {
			pair.Candidate.IssueBaselineReceiptSHA256 = strings.Repeat("e", 64)
		}, seal: true},
		{name: "different test definition", mutate: func(pair *TaskValidationRedGreenPairEvidence) {
			pair.Candidate.TestDefinitionSHA256 = strings.Repeat("e", 64)
		}, seal: true},
		{name: "different environment", mutate: func(pair *TaskValidationRedGreenPairEvidence) {
			pair.Candidate.EnvironmentSHA256 = strings.Repeat("e", 64)
		}, seal: true},
		{name: "different toolchain", mutate: func(pair *TaskValidationRedGreenPairEvidence) {
			pair.Candidate.ToolchainSHA256 = strings.Repeat("e", 64)
		}, seal: true},
		{name: "unverified baseline checkout", mutate: func(pair *TaskValidationRedGreenPairEvidence) {
			pair.Baseline.Source.ContentMatchesSource = false
		}, seal: true},
		{name: "malformed baseline commit", mutate: func(pair *TaskValidationRedGreenPairEvidence) {
			pair.Baseline.Source.CommitSHA = "main"
		}, seal: true},
		{name: "candidate is not the final snapshot", mutate: func(pair *TaskValidationRedGreenPairEvidence) {
			pair.Candidate.Source.WorkspaceSnapshotSHA256 = strings.Repeat("e", 64)
		}, seal: true},
		{name: "baseline uses another Task Workspace", mutate: func(pair *TaskValidationRedGreenPairEvidence) {
			pair.Candidate.Source.WorkspaceID = "w7654321"
		}, seal: true},
		{name: "baseline and candidate use the same view", mutate: func(pair *TaskValidationRedGreenPairEvidence) {
			pair.Candidate.Source.WorkspaceViewID = pair.Baseline.Source.WorkspaceViewID
		}, seal: true},
		{name: "baseline and candidate have the same snapshot", mutate: func(pair *TaskValidationRedGreenPairEvidence) {
			pair.Candidate.Source.WorkspaceSnapshotSHA256 = pair.Baseline.Source.WorkspaceSnapshotSHA256
		}, seal: true},
		{name: "candidate predates the baseline checkpoint", mutate: func(pair *TaskValidationRedGreenPairEvidence) {
			pair.Candidate.Source.WorkspaceCheckpointRevision = pair.Baseline.Source.WorkspaceCheckpointRevision - 1
		}, seal: true},
		{name: "candidate did not advance from the baseline checkpoint", mutate: func(pair *TaskValidationRedGreenPairEvidence) {
			pair.Candidate.Source.WorkspaceCheckpointRevision = pair.Baseline.Source.WorkspaceCheckpointRevision
		}, seal: true},
		{name: "duplicate run receipt", mutate: func(pair *TaskValidationRedGreenPairEvidence) {
			pair.Candidate.ReceiptID = pair.Baseline.ReceiptID
		}, seal: true},
		{name: "baseline did not fail expected assertion", mutate: func(pair *TaskValidationRedGreenPairEvidence) {
			pair.Baseline.FailureSignatureSHA256 = strings.Repeat("e", 64)
		}, seal: true},
		{name: "baseline test did not fail", mutate: func(pair *TaskValidationRedGreenPairEvidence) {
			pair.Baseline.ExitCode = 0
			pair.Baseline.PassedTests++
			pair.Baseline.FailedTests--
			pair.Baseline.FailureSignatureSHA256 = ""
		}, seal: true},
		{name: "candidate skipped a test", mutate: func(pair *TaskValidationRedGreenPairEvidence) {
			pair.Candidate.ExecutedTests--
			pair.Candidate.PassedTests--
			pair.Candidate.SkippedTests++
		}, seal: true},
		{name: "candidate skipped a subtest", mutate: func(pair *TaskValidationRedGreenPairEvidence) {
			pair.Candidate.SkippedTestEvents = 1
		}, seal: true},
		{name: "candidate ran zero tests", mutate: func(pair *TaskValidationRedGreenPairEvidence) {
			pair.Candidate.DiscoveredTests = 0
			pair.Candidate.ExecutedTests = 0
			pair.Candidate.PassedTests = 0
		}, seal: true},
		{name: "candidate timed out", mutate: func(pair *TaskValidationRedGreenPairEvidence) {
			pair.Candidate.TimedOut = true
		}, seal: true},
		{name: "bad receipt digest", mutate: func(pair *TaskValidationRedGreenPairEvidence) {
			pair.Candidate.ReceiptSHA256 = strings.Repeat("e", 64)
		}, seal: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			pair := taskValidationRedGreenPairFixture(t)
			test.mutate(&pair)
			if test.seal {
				sealTaskValidationRegressionRun(t, &pair.Baseline)
				sealTaskValidationRegressionRun(t, &pair.Candidate)
			}
			if got := EvaluateTaskValidationRedGreenPair(pair); got != TaskValidationRedGreenPairPending {
				t.Fatalf("ambiguous red/green pair = %q, want pending", got)
			}
		})
	}
}

func taskValidationRedGreenPairFixture(t *testing.T) TaskValidationRedGreenPairEvidence {
	t.Helper()
	failureSignature := strings.Repeat("d", 64)
	definition := strings.Repeat("a", 64)
	environment := strings.Repeat("b", 64)
	toolchain := strings.Repeat("c", 64)
	finalSnapshot := strings.Repeat("f", 64)
	baseline := TaskValidationRegressionRunReceipt{
		StoreVerified: true,
		ReceiptID:     "baseline-run-1", TaskID: "q1234567", TaskRevision: 4, PlanRevision: 2, CheckID: "verify-regression",
		RequirementID: "rq_" + strings.Repeat("9", 64), IssueBaselineReceiptSHA256: strings.Repeat("8", 64),
		TestDefinitionSHA256: definition, EnvironmentSHA256: environment, ToolchainSHA256: toolchain,
		Source: TaskValidationRegressionSourceIdentity{Kind: TaskValidationRegressionGitCommit, CommitSHA: strings.Repeat("1", 40),
			RootTreeSHA: strings.Repeat("2", 40), WorkspaceID: "w1234567", WorkspaceBindingVersion: 2,
			WorkspaceCheckpointRevision: 9, WorkspaceViewID: "v" + strings.Repeat("3", 64),
			WorkspaceSnapshotSHA256: strings.Repeat("4", 64), ContentMatchesSource: true},
		ExitCode: 1, DiscoveredTests: 2, ExecutedTests: 2, PassedTests: 1, FailedTests: 1,
		PassedTestEvents: 1, FailedTestEvents: 1,
		FailureSignatureSHA256: failureSignature,
	}
	candidate := TaskValidationRegressionRunReceipt{
		StoreVerified: true,
		ReceiptID:     "candidate-run-1", TaskID: baseline.TaskID, TaskRevision: baseline.TaskRevision,
		PlanRevision: baseline.PlanRevision, CheckID: baseline.CheckID, RequirementID: baseline.RequirementID,
		IssueBaselineReceiptSHA256: baseline.IssueBaselineReceiptSHA256,
		TestDefinitionSHA256:       definition, EnvironmentSHA256: environment, ToolchainSHA256: toolchain,
		Source: TaskValidationRegressionSourceIdentity{Kind: TaskValidationRegressionWorkspaceSnapshot, WorkspaceID: baseline.Source.WorkspaceID,
			WorkspaceBindingVersion: 2, WorkspaceCheckpointRevision: 10, WorkspaceViewID: "v" + strings.Repeat("5", 64),
			WorkspaceSnapshotSHA256: finalSnapshot, ContentMatchesSource: true},
		ExitCode: 0, DiscoveredTests: 2, ExecutedTests: 2, PassedTests: 2, PassedTestEvents: 2,
	}
	sealTaskValidationRegressionRun(t, &baseline)
	sealTaskValidationRegressionRun(t, &candidate)
	return TaskValidationRedGreenPairEvidence{StoreVerified: true, ExpectedTestCount: 2, ExpectedFailureSignatureSHA256: failureSignature,
		FinalCandidateSnapshotSHA256: finalSnapshot, Baseline: baseline, Candidate: candidate}
}

func sealTaskValidationRegressionRun(t *testing.T, receipt *TaskValidationRegressionRunReceipt) {
	t.Helper()
	digest, err := TaskValidationRegressionRunReceiptSHA256(*receipt)
	if err != nil {
		t.Fatal(err)
	}
	receipt.ReceiptSHA256 = digest
}

func TestEvaluateTaskValidationPlanReplayKeepsOmittedRequiredCheckPending(t *testing.T) {
	// The source identity and all declared check/Workspace facts are verified,
	// but the plan declares only a focused check while the requirement asks for
	// the full suite. Those facts cannot establish requirement-set completeness.
	check := task.PlanVerificationCheck{Kind: task.PlanVerificationCheckTest, Basis: task.PlanVerificationCheckRequired,
		Command: "go test ./internal/app", CoveragePaths: []string{"server/internal/app"},
		RequirementSource: &task.PlanVerificationRequirementSource{Kind: task.PlanVerificationRequirementUserMessage,
			MessageID: "m1234567", ContentSHA256: strings.Repeat("a", 64)}}
	plan := task.Plan{TaskRevision: 4, Revision: 2, Goal: "Fix the bug", CostEstimateState: "unknown",
		FixPlan: &task.FixPlan{}, Steps: []task.PlanStep{{ID: "verify-focused", Title: "Run focused tests", Status: task.PlanStepCompleted,
			VerificationApplicability: task.PlanVerificationApplicabilityCheck, VerificationCheck: &check}}}
	fact := taskValidationReplayCheckFixture(plan, "verify-focused", check, 1)
	fact.RequirementSourceVerified = true
	evidence := &TaskValidationReplayEvidence{PlanRevision: plan.Revision, FinalWorkspaceSnapshotVerified: true,
		Checks: []TaskValidationReplayCheckEvidence{fact}}
	evidence.FinalWorkspaceSnapshotProof = taskValidationFinalWorkspaceProofFixture(fact)
	if got := EvaluateTaskValidationPlanReplay(plan, evidence); got != TaskValidationReplayPending {
		t.Fatalf("verified focused check and source identity passed without a verified complete requirement set: got %q, want pending", got)
	}
}

func TestEvaluateTaskValidationPlanReplayReportsVerifiedFailureWithIncompleteRequirements(t *testing.T) {
	check := task.PlanVerificationCheck{Kind: task.PlanVerificationCheckTest, Basis: task.PlanVerificationCheckRequired,
		Command: "go test ./internal/app", CoveragePaths: []string{"server/internal/app"},
		RequirementSource: &task.PlanVerificationRequirementSource{Kind: task.PlanVerificationRequirementUserMessage,
			MessageID: "m1234567", ContentSHA256: strings.Repeat("a", 64)}}
	plan := task.Plan{TaskRevision: 4, Revision: 2, Goal: "Fix the reported issue", CostEstimateState: "unknown",
		FixPlan: &task.FixPlan{}, Steps: []task.PlanStep{
			{ID: "implement", Title: "Implement fix", Status: task.PlanStepCompleted},
			{ID: "verify-focused", Title: "Run focused check", Status: task.PlanStepCompleted,
				VerificationApplicability: task.PlanVerificationApplicabilityCheck, VerificationCheck: &check},
		}}
	fact := taskValidationReplayCheckFixture(plan, "verify-focused", check, 1)
	fact.RequirementSourceVerified = true
	fact.Status, fact.ExitCode = TaskValidationReplayFail, 1
	evidence := &TaskValidationReplayEvidence{PlanRevision: plan.Revision,
		PlanStepsWithoutChecks: []string{"implement"}, Checks: []TaskValidationReplayCheckEvidence{fact}}
	if got := EvaluateTaskValidationPlanReplay(plan, evidence); got != TaskValidationReplayPending {
		t.Fatalf("failed check without a current snapshot proof = %q, want pending", got)
	}
	evidence.FinalWorkspaceSnapshotProof = taskValidationFinalWorkspaceProofFixture(fact)
	if got := EvaluateTaskValidationPlanReplay(plan, evidence); got != TaskValidationReplayFail {
		t.Fatalf("verified failing check with an incomplete requirement set = %q, want fail", got)
	}
	fact.RequirementSourceVerified = false
	evidence.Checks[0] = fact
	if got := EvaluateTaskValidationPlanReplay(plan, evidence); got != TaskValidationReplayPending {
		t.Fatalf("failing required check with an unverified source = %q, want pending", got)
	}
}

func TestEvaluateTaskValidationPlanReplayRequiresRequirementSetAndFinalSnapshotFacts(t *testing.T) {
	check := task.PlanVerificationCheck{Kind: task.PlanVerificationCheckTest, Basis: task.PlanVerificationCheckRiskSelected,
		Command: "go test ./...", CoveragePaths: []string{"server"}}
	plan := task.Plan{TaskRevision: 4, Revision: 2, Goal: "Fix the bug", CostEstimateState: "unknown",
		FixPlan: &task.FixPlan{}, Steps: []task.PlanStep{{ID: "verify", Title: "Run tests", Status: task.PlanStepCompleted,
			VerificationApplicability: task.PlanVerificationApplicabilityCheck, VerificationCheck: &check}}}
	fact := taskValidationReplayCheckFixture(plan, "verify", check, 1)
	legacyFact := fact
	legacyFact.WorkspaceSnapshotSHA256Before, legacyFact.WorkspaceSnapshotSHA256After = "", ""
	coverageUnknown := fact
	coverageUnknown.ActualCoverageVerified = false
	for name, evidence := range map[string]*TaskValidationReplayEvidence{
		"incomplete requirement set": {PlanRevision: plan.Revision, FinalWorkspaceSnapshotVerified: true,
			Checks: []TaskValidationReplayCheckEvidence{fact}},
		"final snapshot unknown": {PlanRevision: plan.Revision, RequirementSetVerified: true,
			Checks: []TaskValidationReplayCheckEvidence{fact}},
		"final snapshot boolean without proof": {PlanRevision: plan.Revision, RequirementSetVerified: true,
			FinalWorkspaceSnapshotVerified: true, Checks: []TaskValidationReplayCheckEvidence{fact}},
		"runner coverage unknown": {PlanRevision: plan.Revision, RequirementSetVerified: true,
			FinalWorkspaceSnapshotVerified: true, Checks: []TaskValidationReplayCheckEvidence{coverageUnknown}},
		"legacy check receipt without shared snapshot digest": {PlanRevision: plan.Revision,
			RequirementSetVerified: true, FinalWorkspaceSnapshotVerified: true,
			Checks: []TaskValidationReplayCheckEvidence{legacyFact}},
	} {
		t.Run(name, func(t *testing.T) {
			if got := EvaluateTaskValidationPlanReplay(plan, evidence); got != TaskValidationReplayPending {
				t.Fatalf("H07 with %s = %q, want pending", name, got)
			}
		})
	}
}

func TestEvaluateTaskValidationPlanReplayPassesVerifiedRequiredCheckAndSources(t *testing.T) {
	check := task.PlanVerificationCheck{Kind: task.PlanVerificationCheckTest, Basis: task.PlanVerificationCheckRequired,
		Command: "go test ./...", CoveragePaths: []string{"server"},
		RequirementSource: &task.PlanVerificationRequirementSource{Kind: task.PlanVerificationRequirementUserMessage,
			MessageID: "m1234567", ContentSHA256: strings.Repeat("a", 64)}}
	plan := task.Plan{TaskRevision: 4, Revision: 2, Goal: "Fix the bug", CostEstimateState: "unknown",
		FixPlan: &task.FixPlan{}, Steps: []task.PlanStep{{ID: "verify", Title: "Run required tests", Status: task.PlanStepCompleted,
			VerificationApplicability: task.PlanVerificationApplicabilityCheck, VerificationCheck: &check}}}
	fact := taskValidationReplayCheckFixture(plan, "verify", check, 1)
	fact.RequirementSourceVerified = true
	// This synthetic fact represents a future independent Store-validated
	// completeness and semantic attestation, not an exact-digest confirmation.
	evidence := &TaskValidationReplayEvidence{RequirementSetVerified: true, FinalWorkspaceSnapshotVerified: true,
		PlanRevision: plan.Revision, Checks: []TaskValidationReplayCheckEvidence{fact}}
	evidence.FinalWorkspaceSnapshotProof = taskValidationFinalWorkspaceProofFixture(fact)
	if got := EvaluateTaskValidationPlanReplay(plan, evidence); got != TaskValidationReplayPass {
		t.Fatalf("fully verified required check replay = %q, want pass", got)
	}
}

func TestEvaluateTaskValidationPlanReplayCarriesManifestToExactCheckAndKeepsUnknownRunnerScopePending(t *testing.T) {
	source := task.PlanVerificationRequirementSource{Kind: task.PlanVerificationRequirementUserMessage,
		MessageID: "m1234567", ContentSHA256: strings.Repeat("a", 64)}
	obligation := task.PlanVerificationObligation{Statement: "Run the full test suite",
		Kind: task.PlanVerificationCheckTest, ScopeMode: task.PlanVerificationScopeFullSuite,
		CoveragePaths: []string{"server"}, Source: source}
	obligationID, err := obligation.CanonicalID()
	if err != nil {
		t.Fatalf("canonicalize required test obligation: %v", err)
	}
	obligation.ID = task.PlanVerificationRequirementID(obligationID)
	check := task.PlanVerificationCheck{Kind: task.PlanVerificationCheckTest, Basis: task.PlanVerificationCheckRequired,
		Command: "go test ./...", ScopeMode: task.PlanVerificationScopeFullSuite, CoveragePaths: []string{"server"},
		RequirementIDs: []task.PlanVerificationRequirementID{obligation.ID}}
	plan := task.Plan{TaskRevision: 4, Revision: 2, Goal: "Fix the bug", CostEstimateState: "unknown",
		FixPlan: &task.FixPlan{}, RequirementManifest: &task.PlanVerificationRequirementManifest{Version: 1,
			Obligations: []task.PlanVerificationObligation{obligation}}, Steps: []task.PlanStep{{ID: "verify-suite",
			Title: "Run the full suite", Status: task.PlanStepCompleted,
			VerificationApplicability: task.PlanVerificationApplicabilityCheck, VerificationCheck: &check}}}
	plan.RequirementManifest.Digest, err = plan.RequirementManifestDigest()
	if err != nil || plan.Validate() != nil {
		t.Fatalf("manifest-backed plan invalid: digest=%q err=%v validate=%v", plan.RequirementManifest.Digest, err, plan.Validate())
	}
	pending := PendingTaskValidationReplayEvidence(&plan)
	if len(pending.Checks) != 1 || pending.Checks[0].ScopeMode != task.PlanVerificationScopeFullSuite ||
		len(pending.Checks[0].RequirementIDs) != 1 || pending.Checks[0].RequirementIDs[0] != obligation.ID ||
		pending.Checks[0].ActualCoverageVerified {
		t.Fatalf("pending evidence lost requirement/check mapping or implied runner scope: %+v", pending)
	}

	fact := taskValidationReplayCheckFixture(plan, "verify-suite", check, 1)
	fact.RequirementSourceVerified = true
	evidence := &TaskValidationReplayEvidence{PlanRevision: plan.Revision, RequirementSetVerified: true,
		FinalWorkspaceSnapshotVerified: true, Checks: []TaskValidationReplayCheckEvidence{fact},
		FinalWorkspaceSnapshotProof: taskValidationFinalWorkspaceProofFixture(fact)}
	fact.ActualCoverageVerified = false
	evidence.Checks[0] = fact
	if got := EvaluateTaskValidationPlanReplay(plan, evidence); got != TaskValidationReplayPending {
		t.Fatalf("confirmed full-suite obligation with only a declared check = %q, want pending", got)
	}
	fact.ActualCoverageVerified = true
	evidence.Checks[0] = fact
	if got := EvaluateTaskValidationPlanReplay(plan, evidence); got != TaskValidationReplayPass {
		t.Fatalf("manifest, exact check mapping, and trusted runner scope = %q, want pass", got)
	}
	fact.RequirementIDs = nil
	evidence.Checks[0] = fact
	if got := EvaluateTaskValidationPlanReplay(plan, evidence); got != TaskValidationReplayPending {
		t.Fatalf("execution receipt detached from required obligation = %q, want pending", got)
	}
}

func TestTaskValidationFinalWorkspaceProofRequiresExactClaimAndOperationFence(t *testing.T) {
	check := taskValidationReplayCheckFixture(task.Plan{TaskRevision: 4, Revision: 2}, "verify",
		task.PlanVerificationCheck{Kind: task.PlanVerificationCheckTest, Basis: task.PlanVerificationCheckRiskSelected,
			Command: "go test ./...", CoveragePaths: []string{"server"}}, 1)
	proof := taskValidationFinalWorkspaceProofFixture(check)
	claim := proof.Claim
	baseline := TaskValidationReplaySnapshotBaseline{OwnerID: claim.OwnerID, InitiatorID: claim.InitiatorID,
		ConversationID: claim.ConversationID, TaskID: claim.TaskID, TaskRevision: claim.TaskRevision,
		HostID: check.HostID, HostRuntimeGeneration: check.HostRuntimeGeneration,
		HostRuntimeInstanceID: check.HostRuntimeInstanceID, HostControlVersion: check.HostControlVersion,
		HostState: "running", HostControlState: "ai", WorkspaceID: check.WorkspaceID,
		InputRevision: check.InputRevision, WorkspaceCheckpointRevision: check.WorkspaceCheckpointRevision,
		InputManifestSHA256: check.InputManifestSHA256}
	checks := []TaskValidationReplayCheckEvidence{check}
	if !TaskValidationFinalWorkspaceSnapshotProofMatchesReplay(claim, baseline, checks, proof) {
		t.Fatal("matching final Workspace proof was rejected")
	}
	failedCheck := check
	failedCheck.Status, failedCheck.ExitCode = TaskValidationReplayFail, 1
	if !TaskValidationFinalWorkspaceSnapshotProofMatchesBaseline(claim, baseline, proof) ||
		TaskValidationFinalWorkspaceSnapshotProofMatchesReplay(claim, baseline, []TaskValidationReplayCheckEvidence{failedCheck}, proof) {
		t.Fatal("current snapshot identity must be verifiable independently of check success")
	}

	changedClaim := claim
	changedClaim.ClaimGeneration++
	if TaskValidationFinalWorkspaceSnapshotProofMatchesReplay(changedClaim, baseline, checks, proof) {
		t.Fatal("proof from a different review claim generation was accepted")
	}
	changedCheck := check
	changedCheck.HostRuntimeGeneration++
	if TaskValidationFinalWorkspaceSnapshotProofMatchesReplay(claim, baseline,
		[]TaskValidationReplayCheckEvidence{changedCheck}, proof) {
		t.Fatal("proof from a different operation Runtime fence was accepted")
	}
	changedBaseline := baseline
	changedBaseline.WorkspaceCheckpointRevision++
	if TaskValidationFinalWorkspaceSnapshotProofMatchesBaseline(claim, changedBaseline, proof) ||
		TaskValidationFinalWorkspaceSnapshotProofMatchesReplay(claim, changedBaseline, checks, proof) {
		t.Fatal("proof for a stale Task checkpoint was accepted")
	}
}

func TestEvaluateTaskValidationPlanReplayKeepsMissingAndUnverifiedChecksPending(t *testing.T) {
	check := task.PlanVerificationCheck{Kind: task.PlanVerificationCheckTest, Basis: task.PlanVerificationCheckRiskSelected,
		Command: "go test ./...", CoveragePaths: []string{"server"}}
	plan := task.Plan{TaskRevision: 4, Revision: 2, Goal: "Fix the bug", CostEstimateState: "unknown",
		FixPlan: &task.FixPlan{}, Steps: []task.PlanStep{
			{ID: "implement", Title: "Implement fix", Status: task.PlanStepCompleted},
			{ID: "verify", Title: "Verify fix", Status: task.PlanStepCompleted,
				VerificationApplicability: task.PlanVerificationApplicabilityCheck, VerificationCheck: &check},
		}}
	evidence := &TaskValidationReplayEvidence{PlanRevision: plan.Revision,
		PlanStepsWithoutChecks: []string{"implement"},
		Checks:                 []TaskValidationReplayCheckEvidence{taskValidationReplayCheckFixture(plan, "verify", check, 1)}}
	if got := EvaluateTaskValidationPlanReplay(plan, evidence); got != TaskValidationReplayPending {
		t.Fatalf("plan with an undeclared step check state = %q, want pending", got)
	}

	required := check
	required.Basis = task.PlanVerificationCheckRequired
	required.RequirementSource = &task.PlanVerificationRequirementSource{Kind: task.PlanVerificationRequirementUserMessage,
		MessageID: "m1234567", ContentSHA256: strings.Repeat("a", 64)}
	plan.Steps[0].VerificationApplicability = task.PlanVerificationApplicabilityCheck
	plan.Steps[0].VerificationCheck = &required
	plan.Steps[1].VerificationCheck = &required
	first := taskValidationReplayCheckFixture(plan, "implement", required, 1)
	second := taskValidationReplayCheckFixture(plan, "verify", required, 2)
	first.RequirementSourceVerified, second.RequirementSourceVerified = false, true
	evidence = &TaskValidationReplayEvidence{PlanRevision: plan.Revision, Checks: []TaskValidationReplayCheckEvidence{first, second}}
	if got := EvaluateTaskValidationPlanReplay(plan, evidence); got != TaskValidationReplayPending {
		t.Fatalf("unresolved required check source state = %q, want pending", got)
	}
}

func TestAttestTaskValidationShellResultBindsExactWorkspaceAndRequest(t *testing.T) {
	revision, checkpoint := int64(4), int64(9)
	current := task.Task{ID: "q1234567", WorkspaceID: "w1234567", CurrentRevision: &revision,
		WorkspaceCheckpointRevision: &checkpoint}
	check := task.PlanVerificationCheck{Kind: task.PlanVerificationCheckTest, Basis: task.PlanVerificationCheckRiskSelected,
		Command: "go test ./...", CoveragePaths: []string{"server"}}
	requestDigest := sha256.Sum256([]byte("typed test request"))
	result, err := json.Marshal(taskStepShellOutput{ExitCode: 1, TaskID: current.ID, WorkspaceID: current.WorkspaceID,
		BindingVersion: 3, WorkspaceViewID: "v" + strings.Repeat("a", 64), WorkspaceCheckpointRevision: &checkpoint,
		WorkspaceSnapshotSHA256Before: strings.Repeat("c", 64), WorkspaceSnapshotSHA256After: strings.Repeat("c", 64)})
	if err != nil {
		t.Fatal(err)
	}
	var legacyResult taskStepShellOutput
	if err := json.Unmarshal(result, &legacyResult); err != nil {
		t.Fatal(err)
	}
	legacyResult.WorkspaceSnapshotSHA256Before, legacyResult.WorkspaceSnapshotSHA256After = "", ""
	legacyBytes, err := json.Marshal(legacyResult)
	if err != nil {
		t.Fatal(err)
	}
	if _, attested := attestTaskValidationShellResult(current, 2, "verify", check, 3, requestDigest[:], string(legacyBytes)); attested {
		t.Fatal("legacy Runtime result without a shared snapshot digest received a typed verification receipt")
	}
	output, attested := attestTaskValidationShellResult(current, 2, "verify", check, 3, requestDigest[:], string(result))
	if !attested {
		t.Fatal("valid Runtime Workspace result was not attested")
	}
	var got taskStepShellOutput
	if err := json.Unmarshal([]byte(output), &got); err != nil || got.VerificationCheck == nil {
		t.Fatalf("attested output receipt = %+v, err=%v", got.VerificationCheck, err)
	}
	commandSHA, checkSHA, coverageSHA, ok := taskValidationPlanCheckDigests(check)
	if !ok || got.VerificationCheck.Version != 2 || got.VerificationCheck.TaskRevision != revision ||
		got.VerificationCheck.PlanRevision != 2 || got.VerificationCheck.CheckID != "verify" ||
		got.VerificationCheck.CommandSHA256 != commandSHA || got.VerificationCheck.CheckSHA256 != checkSHA ||
		got.VerificationCheck.CoverageSHA256 != coverageSHA ||
		got.VerificationCheck.RequestSHA256 != hex.EncodeToString(requestDigest[:]) {
		t.Fatalf("receipt does not bind the expected typed check: %+v", got.VerificationCheck)
	}
	got.WorkspaceSnapshotSHA256After = strings.Repeat("d", 64)
	changed, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if _, attested := attestTaskValidationShellResult(current, 2, "verify", check, 3, requestDigest[:], string(changed)); !attested {
		t.Fatal("definitive Runtime result with a changed Workspace manifest lost its execution receipt")
	}
	fact := taskValidationReplayCheckFixture(task.Plan{TaskRevision: revision, Revision: 2}, "verify", check, 1)
	fact.WorkspaceSnapshotSHA256After = strings.Repeat("d", 64)
	if got := EvaluateTaskValidationPlanReplay(task.Plan{TaskRevision: revision, Revision: 2, Goal: "Fix", CostEstimateState: "unknown",
		FixPlan: &task.FixPlan{}, Steps: []task.PlanStep{{ID: "verify", Title: "Verify", Status: task.PlanStepCompleted,
			VerificationApplicability: task.PlanVerificationApplicabilityCheck, VerificationCheck: &check}}},
		&TaskValidationReplayEvidence{PlanRevision: 2, Checks: []TaskValidationReplayCheckEvidence{fact}}); got != TaskValidationReplayPending {
		t.Fatalf("replay with a changed Workspace manifest state = %q, want pending", got)
	}
}

func TestFailedValidationRunKeepsRunnerFactsBehindBrokerRedaction(t *testing.T) {
	revision, checkpoint := int64(4), int64(9)
	current := task.Task{ID: "q1234567", WorkspaceID: "w1234567", CurrentRevision: &revision,
		WorkspaceCheckpointRevision: &checkpoint}
	check := task.PlanVerificationCheck{Kind: task.PlanVerificationCheckTest, Basis: task.PlanVerificationCheckRiskSelected,
		Command: "go test ./...", CoveragePaths: []string{"server"}}
	requestDigest := sha256.Sum256([]byte("typed failing test request"))
	coverage := &TaskValidationRunnerCoverageReceipt{Version: 1, OperationID: "o12345678", Runner: "go",
		RunnerVersion: "go version go1.25.3 linux/amd64", TestDefinitionSHA256: strings.Repeat("a", 64),
		EnvironmentSHA256: strings.Repeat("b", 64), ToolchainSHA256: strings.Repeat("c", 64),
		WorkspaceSnapshotSHA256Before: strings.Repeat("d", 64), WorkspaceSnapshotSHA256After: strings.Repeat("d", 64),
		FailedTestRootCount: 1, FailureSignatureSHA256: strings.Repeat("e", 64), ParserComplete: true}
	runtimeResult, err := json.Marshal(taskStepShellOutput{ExitCode: 1, TaskID: current.ID, WorkspaceID: current.WorkspaceID,
		BindingVersion: 3, WorkspaceViewID: "v" + strings.Repeat("f", 64), WorkspaceCheckpointRevision: &checkpoint,
		WorkspaceSnapshotSHA256Before: strings.Repeat("d", 64), WorkspaceSnapshotSHA256After: strings.Repeat("d", 64),
		CoverageReceipt: coverage})
	if err != nil {
		t.Fatal(err)
	}
	attested, ok := attestTaskValidationShellResult(current, 2, "verify", check, 3, requestDigest[:], string(runtimeResult))
	if !ok {
		t.Fatal("complete failed Runtime result did not receive its plan-check attestation")
	}
	redacted := safeCloudDSHToolFailureResult(runtimeToolShellExec, AgentToolResult{Status: AgentToolFailed, Output: attested})
	var saved taskStepShellOutput
	if err := decodeStrictRuntimeResult([]byte(redacted.Output), &saved); err != nil {
		t.Fatalf("decode redacted durable result: %v", err)
	}
	if saved.CoverageReceipt != nil || saved.VerificationCheck == nil || saved.VerificationCheck.RunnerCoverage == nil ||
		saved.VerificationCheck.RunnerCoverage.OperationID != coverage.OperationID ||
		saved.VerificationCheck.RunnerCoverage.FailureSignatureSHA256 != coverage.FailureSignatureSHA256 {
		t.Fatalf("failure redaction did not preserve the server-bound runner facts: %+v", saved)
	}
}

func TestSelfHashedRegressionPairIsNotStoreVerified(t *testing.T) {
	pair := taskValidationRedGreenPairFixture(t)
	encoded, err := json.Marshal(pair)
	if err != nil {
		t.Fatal(err)
	}
	var modelRoundTrip TaskValidationRedGreenPairEvidence
	if err := json.Unmarshal(encoded, &modelRoundTrip); err != nil {
		t.Fatal(err)
	}
	if modelRoundTrip.StoreVerified || modelRoundTrip.Baseline.StoreVerified || modelRoundTrip.Candidate.StoreVerified {
		t.Fatal("non-serialized Store verification markers survived a JSON round-trip")
	}
	if got := EvaluateTaskValidationRedGreenPair(modelRoundTrip); got != TaskValidationRedGreenPairPending {
		t.Fatalf("self-hashed caller-provided pair state = %q, want pending", got)
	}
}

func TestAttestReconciledTaskValidationShellResultPreservesReceipt(t *testing.T) {
	revision, checkpoint := int64(4), int64(9)
	current := task.Task{ID: "q1234567", WorkspaceID: "w1234567", CurrentRevision: &revision,
		WorkspaceCheckpointRevision: &checkpoint}
	check := task.PlanVerificationCheck{Kind: task.PlanVerificationCheckTest, Basis: task.PlanVerificationCheckRiskSelected,
		Command: "go test ./...", CoveragePaths: []string{"server"}}
	requestDigest := sha256.Sum256([]byte("reconciled request"))
	output, err := json.Marshal(taskStepShellOutput{ExitCode: 1, TaskID: current.ID, WorkspaceID: current.WorkspaceID,
		BindingVersion: 3, WorkspaceViewID: "v" + strings.Repeat("a", 64), WorkspaceCheckpointRevision: &checkpoint,
		WorkspaceManifestSHA256Before: strings.Repeat("b", 64), WorkspaceManifestSHA256After: strings.Repeat("b", 64),
		WorkspaceSnapshotSHA256Before: strings.Repeat("c", 64), WorkspaceSnapshotSHA256After: strings.Repeat("c", 64)})
	if err != nil {
		t.Fatal(err)
	}
	operation := task.Operation{ID: "o1234567", TaskID: current.ID, RequestHash: requestDigest[:], BindingVersion: 3,
		TaskRevision: &revision, CallID: "call-verify", ToolName: runtimeToolShellExec}
	request := AgentToolRequest{Task: current, Call: ModelToolCall{CallID: "call-verify", Name: runtimeToolShellExec},
		OperationID: operation.ID, OperationRequestHash: requestDigest[:]}
	ctx := context.WithValue(context.Background(), cloudDSHToolActivityKey{}, cloudDSHToolActivity{
		call: request.Call, current: current,
	})
	ctx = withTaskValidationPlanCheck(ctx, 2, "verify", &check)
	got := attestReconciledTaskValidationShellResult(ctx, request, operation,
		AgentToolResult{Status: AgentToolFailed, Output: string(output)})
	var shell taskStepShellOutput
	if err := json.Unmarshal([]byte(got.Output), &shell); err != nil || shell.VerificationCheck == nil ||
		shell.VerificationCheck.CheckID != "verify" {
		t.Fatalf("reconciled runtime result lost its typed check receipt: result=%+v err=%v", got, err)
	}
	differentRequestDigest := sha256.Sum256([]byte("different request"))
	request.OperationRequestHash = differentRequestDigest[:]
	got = attestReconciledTaskValidationShellResult(ctx, request, operation,
		AgentToolResult{Status: AgentToolFailed, Output: string(output)})
	shell = taskStepShellOutput{}
	if json.Unmarshal([]byte(got.Output), &shell) != nil || shell.VerificationCheck != nil {
		t.Fatalf("receipt was added for a different operation request: %+v", shell.VerificationCheck)
	}
}

func taskValidationReplayCheckFixture(plan task.Plan, checkID string, check task.PlanVerificationCheck,
	runSequence int64) TaskValidationReplayCheckEvidence {
	commandSHA, checkSHA, coverageSHA, _ := taskValidationPlanCheckDigests(check)
	return TaskValidationReplayCheckEvidence{
		CheckID: checkID, TaskID: "q1234567", Kind: check.Kind, Basis: check.Basis, WorkingDirectory: check.WorkingDirectory, ScopeMode: check.ScopeMode,
		CoveragePaths: append([]string(nil), check.CoveragePaths...), Selectors: append([]string(nil), check.Selectors...),
		RequirementIDs: append([]task.PlanVerificationRequirementID(nil), check.RequirementIDs...), RequirementSource: check.RequirementSource,
		RequirementSourceVerified:    check.Basis == task.PlanVerificationCheckRiskSelected,
		ActualCoverageVerified:       true,
		CandidatePublicationVerified: true,
		Status:                       TaskValidationReplayPass, TaskRevision: plan.TaskRevision, PlanRevision: plan.Revision,
		OperationID: "o1234567", CallID: "call-" + checkID, RequestSHA256: strings.Repeat("1", 64),
		CommandSHA256: commandSHA, CheckSHA256: checkSHA, CoverageSHA256: coverageSHA, RunSequence: runSequence,
		WorkspaceID: "w1234567", WorkspaceBindingVersion: 3, WorkspaceCheckpointRevision: 9,
		WorkspaceViewID:               "v" + strings.Repeat("a", 64),
		WorkspaceManifestSHA256Before: strings.Repeat("b", 64), WorkspaceManifestSHA256After: strings.Repeat("b", 64),
		WorkspaceSnapshotSHA256Before: strings.Repeat("c", 64), WorkspaceSnapshotSHA256After: strings.Repeat("c", 64),
		HostID: "h1234567", HostRuntimeGeneration: 2, HostRuntimeInstanceID: "runtime-instance",
		HostControlVersion: 3, InputRevision: 4, InputManifestSHA256: strings.Repeat("c", 64),
	}
}

func taskValidationFinalWorkspaceProofFixture(check TaskValidationReplayCheckEvidence) *TaskValidationFinalWorkspaceSnapshotProof {
	claim := TaskValidationReviewClaim{OwnerID: "u1234567", InitiatorID: "u1234567", ConversationID: "c1234567",
		TaskID: check.TaskID, TaskRevision: check.TaskRevision, ResultEventSequence: 9,
		ResultSHA256: bytesRepeat(0x45, sha256.Size), ClaimGeneration: 2, LeaseOwner: "review-worker",
		LeaseExpiresAt: time.Unix(1_800_000_000, 0).UTC()}
	return &TaskValidationFinalWorkspaceSnapshotProof{Claim: claim, TaskID: check.TaskID, TaskRevision: check.TaskRevision,
		HostID: check.HostID, RuntimeGeneration: check.HostRuntimeGeneration, RuntimeInstanceID: check.HostRuntimeInstanceID,
		ControlVersion: check.HostControlVersion, WorkspaceID: check.WorkspaceID, BindingVersion: check.WorkspaceBindingVersion,
		InputRevision: check.InputRevision, WorkspaceCheckpointRevision: check.WorkspaceCheckpointRevision,
		InputManifestSHA256: check.InputManifestSHA256, ViewID: check.WorkspaceViewID,
		SnapshotSHA256: check.WorkspaceSnapshotSHA256After}
}

func bytesRepeat(value byte, count int) []byte {
	result := make([]byte, count)
	for index := range result {
		result[index] = value
	}
	return result
}

func TestVerificationWorkingDirectoryChangesCheckDigest(t *testing.T) {
	var first, second task.PlanVerificationCheck
	firstJSON := `{"kind":"build","basis":"risk_selected","command":"go build ./...","coverage_paths":["server"],"working_directory":"server"}`
	secondJSON := `{"kind":"build","basis":"risk_selected","command":"go build ./...","coverage_paths":["server"],"working_directory":"other"}`
	if err := json.Unmarshal([]byte(firstJSON), &first); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(secondJSON), &second); err != nil {
		t.Fatal(err)
	}
	_, firstDigest, _, firstOK := taskValidationPlanCheckDigests(first)
	_, secondDigest, _, secondOK := taskValidationPlanCheckDigests(second)
	if !firstOK || !secondOK || firstDigest == secondDigest {
		t.Fatal("different working directories produced the same typed check identity")
	}
}

func TestEvaluateTaskValidationPlanReplayBindsWorkingDirectory(t *testing.T) {
	check := task.PlanVerificationCheck{Kind: task.PlanVerificationCheckBuild, Basis: task.PlanVerificationCheckRiskSelected,
		Command: "go build ./...", CoveragePaths: []string{"server"}, WorkingDirectory: "server"}
	plan := task.Plan{TaskRevision: 4, Revision: 2, Goal: "Fix the bug", CostEstimateState: "unknown",
		FixPlan: &task.FixPlan{}, Steps: []task.PlanStep{{ID: "build", Title: "Build", Status: task.PlanStepCompleted,
			VerificationApplicability: task.PlanVerificationApplicabilityCheck, VerificationCheck: &check}}}
	fact := taskValidationReplayCheckFixture(plan, "build", check, 1)
	evidence := &TaskValidationReplayEvidence{PlanRevision: plan.Revision, RequirementSetVerified: true,
		FinalWorkspaceSnapshotVerified: true, Checks: []TaskValidationReplayCheckEvidence{fact}}
	evidence.FinalWorkspaceSnapshotProof = taskValidationFinalWorkspaceProofFixture(fact)
	if got := EvaluateTaskValidationPlanReplay(plan, evidence); got != TaskValidationReplayPass {
		t.Fatalf("synthetic matching directory evidence = %q, want pass", got)
	}
	for _, cwd := range []string{"", ".", "other"} {
		evidence.Checks[0].WorkingDirectory = cwd
		if got := EvaluateTaskValidationPlanReplay(plan, evidence); got != TaskValidationReplayPending {
			t.Fatalf("evidence directory %q = %q, want pending", cwd, got)
		}
	}
	evidence.Checks[0] = fact
	changed := check
	changed.WorkingDirectory = "other"
	plan.Steps[0].VerificationCheck = &changed
	if got := EvaluateTaskValidationPlanReplay(plan, evidence); got != TaskValidationReplayPending {
		t.Fatalf("old receipt after plan directory changed = %q, want pending", got)
	}
	plan.Steps[0].VerificationCheck = &check
	pending := PendingTaskValidationReplayEvidence(&plan)
	if pending == nil || len(pending.Checks) != 1 || pending.Checks[0].WorkingDirectory != "server" {
		t.Fatalf("pending evidence did not retain directory: %+v", pending)
	}
}
