package app

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"

	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
)

// TaskValidationRegressionSourceKind says which immutable source was tested.
// A G13 baseline must point at an exact Git commit/tree; the candidate must
// point at a verified final Workspace snapshot.
type TaskValidationRegressionSourceKind string

const (
	TaskValidationRegressionGitCommit         TaskValidationRegressionSourceKind = "git_commit"
	TaskValidationRegressionWorkspaceSnapshot TaskValidationRegressionSourceKind = "workspace_snapshot"
)

type TaskValidationRegressionSourceIdentity struct {
	Kind                        TaskValidationRegressionSourceKind `json:"kind"`
	CommitSHA                   string                             `json:"commit_sha,omitempty"`
	RootTreeSHA                 string                             `json:"root_tree_sha,omitempty"`
	WorkspaceID                 string                             `json:"workspace_id,omitempty"`
	WorkspaceBindingVersion     int64                              `json:"workspace_binding_version,omitempty"`
	WorkspaceCheckpointRevision int64                              `json:"workspace_checkpoint_revision,omitempty"`
	WorkspaceViewID             string                             `json:"workspace_view_id,omitempty"`
	WorkspaceSnapshotSHA256     string                             `json:"workspace_snapshot_sha256,omitempty"`
	// ContentMatchesSource is Store-owned evidence that a materialized source
	// matches its Git commit/tree or candidate snapshot. It is never model input.
	ContentMatchesSource bool `json:"content_matches_source"`
}

// TaskValidationRegressionRunReceipt is a server-attested run of one exact
// test definition. ReceiptSHA256 is the canonical hash of the remaining run
// fields; database/API callers must still authorize and validate its source
// and runner provenance before treating it as evidence.
type TaskValidationRegressionRunReceipt struct {
	// StoreVerified is an in-process trust marker set only after Store rebuilds
	// this receipt from authorized runner and source records. It is never
	// accepted from JSON or included in a reviewer prompt.
	StoreVerified              bool                                   `json:"-"`
	ReceiptID                  string                                 `json:"receipt_id"`
	ReceiptSHA256              string                                 `json:"receipt_sha256"`
	TaskID                     string                                 `json:"task_id"`
	TaskRevision               int64                                  `json:"task_revision"`
	PlanRevision               int64                                  `json:"plan_revision"`
	CheckID                    string                                 `json:"check_id"`
	RequirementID              string                                 `json:"requirement_id"`
	IssueBaselineReceiptSHA256 string                                 `json:"issue_baseline_receipt_sha256"`
	TestDefinitionSHA256       string                                 `json:"test_definition_sha256"`
	EnvironmentSHA256          string                                 `json:"environment_sha256"`
	ToolchainSHA256            string                                 `json:"toolchain_sha256"`
	Source                     TaskValidationRegressionSourceIdentity `json:"source"`
	ExitCode                   int                                    `json:"exit_code"`
	TimedOut                   bool                                   `json:"timed_out"`
	DiscoveredTests            int                                    `json:"discovered_tests"`
	ExecutedTests              int                                    `json:"executed_tests"`
	PassedTests                int                                    `json:"passed_tests"`
	FailedTests                int                                    `json:"failed_tests"`
	SkippedTests               int                                    `json:"skipped_tests"`
	PassedTestEvents           int                                    `json:"passed_test_events"`
	FailedTestEvents           int                                    `json:"failed_test_events"`
	SkippedTestEvents          int                                    `json:"skipped_test_events"`
	FailureSignatureSHA256     string                                 `json:"failure_signature_sha256,omitempty"`
}

type TaskValidationRedGreenPairEvidence struct {
	// StoreVerified prevents caller-supplied fields plus an unkeyed self-hash
	// from being mistaken for a persisted pair. Store must rebuild the pair
	// from durable run and source records before evaluating it.
	StoreVerified                  bool                               `json:"-"`
	ExpectedTestCount              int                                `json:"expected_test_count"`
	ExpectedFailureSignatureSHA256 string                             `json:"expected_failure_signature_sha256"`
	FinalCandidateSnapshotSHA256   string                             `json:"final_candidate_snapshot_sha256"`
	Baseline                       TaskValidationRegressionRunReceipt `json:"baseline"`
	Candidate                      TaskValidationRegressionRunReceipt `json:"candidate"`
}

type TaskValidationRedGreenPairState string

const (
	TaskValidationRedGreenPairPending    TaskValidationRedGreenPairState = "pending"
	TaskValidationRedGreenPairRedToGreen TaskValidationRedGreenPairState = "red_to_green"
	TaskValidationRedGreenPairStillFails TaskValidationRedGreenPairState = "still_failing"
)

// TaskValidationRegressionRunReceiptSHA256 produces the receipt digest that
// Store must persist alongside an authorized run. It is an integrity check,
// not a substitute for Store authorization or source verification.
func TaskValidationRegressionRunReceiptSHA256(receipt TaskValidationRegressionRunReceipt) (string, error) {
	receipt.ReceiptSHA256 = ""
	encoded, err := json.Marshal(receipt)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:]), nil
}

// EvaluateTaskValidationRedGreenPair returns red_to_green only when the same
// nonempty test definition ran without skips on a verified exact baseline
// source and on the final candidate snapshot, using matching toolchain and
// environment identities. Missing provenance, timeouts, skips, zero tests,
// mismatched snapshots, or malformed receipts stay pending. A reliable
// candidate failure is still failing; it is not a green result.
func EvaluateTaskValidationRedGreenPair(evidence TaskValidationRedGreenPairEvidence) TaskValidationRedGreenPairState {
	baseline, candidate := evidence.Baseline, evidence.Candidate
	if !evidence.StoreVerified || !baseline.StoreVerified || !candidate.StoreVerified ||
		evidence.ExpectedTestCount < 1 || !validSyncDigest(evidence.ExpectedFailureSignatureSHA256) ||
		!validSyncDigest(evidence.FinalCandidateSnapshotSHA256) || !validTaskValidationRegressionRunReceipt(baseline) ||
		!validTaskValidationRegressionRunReceipt(candidate) || baseline.ReceiptID == candidate.ReceiptID ||
		baseline.TaskID != candidate.TaskID || baseline.TaskRevision != candidate.TaskRevision ||
		baseline.PlanRevision != candidate.PlanRevision || baseline.CheckID != candidate.CheckID ||
		baseline.RequirementID != candidate.RequirementID ||
		baseline.IssueBaselineReceiptSHA256 != candidate.IssueBaselineReceiptSHA256 ||
		baseline.TestDefinitionSHA256 != candidate.TestDefinitionSHA256 ||
		baseline.EnvironmentSHA256 != candidate.EnvironmentSHA256 || baseline.ToolchainSHA256 != candidate.ToolchainSHA256 ||
		baseline.Source.Kind != TaskValidationRegressionGitCommit || candidate.Source.Kind != TaskValidationRegressionWorkspaceSnapshot ||
		!baseline.Source.ContentMatchesSource || !candidate.Source.ContentMatchesSource ||
		baseline.Source.WorkspaceID != candidate.Source.WorkspaceID ||
		baseline.Source.WorkspaceBindingVersion != candidate.Source.WorkspaceBindingVersion ||
		baseline.Source.WorkspaceCheckpointRevision >= candidate.Source.WorkspaceCheckpointRevision ||
		baseline.Source.WorkspaceViewID == candidate.Source.WorkspaceViewID ||
		baseline.Source.WorkspaceSnapshotSHA256 == candidate.Source.WorkspaceSnapshotSHA256 ||
		candidate.Source.WorkspaceSnapshotSHA256 != evidence.FinalCandidateSnapshotSHA256 ||
		!taskValidationRegressionRunHasExactTestSet(baseline, evidence.ExpectedTestCount) ||
		!taskValidationRegressionRunHasExactTestSet(candidate, evidence.ExpectedTestCount) {
		return TaskValidationRedGreenPairPending
	}
	if !validTaskValidationRegressionBaselineFailure(baseline, evidence.ExpectedFailureSignatureSHA256) {
		return TaskValidationRedGreenPairPending
	}
	if candidate.FailedTestEvents > 0 && candidate.ExitCode != 0 && validSyncDigest(candidate.FailureSignatureSHA256) {
		return TaskValidationRedGreenPairStillFails
	}
	if candidate.ExitCode == 0 && candidate.FailedTests == 0 && candidate.FailedTestEvents == 0 &&
		candidate.PassedTests == evidence.ExpectedTestCount && candidate.PassedTestEvents >= evidence.ExpectedTestCount &&
		candidate.SkippedTestEvents == 0 &&
		candidate.FailureSignatureSHA256 == "" {
		return TaskValidationRedGreenPairRedToGreen
	}
	return TaskValidationRedGreenPairPending
}

func validTaskValidationRegressionRunReceipt(receipt TaskValidationRegressionRunReceipt) bool {
	if !receipt.StoreVerified || !domain.ValidTaskID(receipt.TaskID) || receipt.TaskRevision < 0 || receipt.PlanRevision < 1 || receipt.ExitCode < 0 ||
		!taskValidationRegressionIdentifier(receipt.ReceiptID, 256) || !taskValidationRegressionIdentifier(receipt.CheckID, 40) ||
		!validTaskPlanRequirementID(receipt.RequirementID) || !validSyncDigest(receipt.IssueBaselineReceiptSHA256) ||
		!validSyncDigest(receipt.TestDefinitionSHA256) || !validSyncDigest(receipt.EnvironmentSHA256) ||
		!validSyncDigest(receipt.ToolchainSHA256) || !validTaskValidationRegressionSourceIdentity(receipt.Source) ||
		!validSyncDigest(receipt.ReceiptSHA256) || !taskValidationRegressionCountsAreConsistent(receipt) {
		return false
	}
	digest, err := TaskValidationRegressionRunReceiptSHA256(receipt)
	return err == nil && digest == receipt.ReceiptSHA256
}

func validTaskPlanRequirementID(value string) bool {
	return len(value) == 67 && strings.HasPrefix(value, "rq_") && validSyncDigest(value[3:])
}

func validTaskValidationRegressionSourceIdentity(source TaskValidationRegressionSourceIdentity) bool {
	switch source.Kind {
	case TaskValidationRegressionGitCommit:
		return validTaskValidationGitSHA1(source.CommitSHA) && validTaskValidationGitSHA1(source.RootTreeSHA) &&
			source.WorkspaceID != "" && validRuntimeWorkspaceID(source.WorkspaceID) && source.WorkspaceBindingVersion > 0 &&
			source.WorkspaceCheckpointRevision >= 0 && taskWorkspaceViewIDPattern.MatchString(source.WorkspaceViewID) &&
			validSyncDigest(source.WorkspaceSnapshotSHA256)
	case TaskValidationRegressionWorkspaceSnapshot:
		return source.CommitSHA == "" && source.RootTreeSHA == "" && source.WorkspaceID != "" &&
			validRuntimeWorkspaceID(source.WorkspaceID) && source.WorkspaceBindingVersion > 0 &&
			source.WorkspaceCheckpointRevision >= 0 && taskWorkspaceViewIDPattern.MatchString(source.WorkspaceViewID) &&
			validSyncDigest(source.WorkspaceSnapshotSHA256)
	default:
		return false
	}
}

func validTaskValidationGitSHA1(value string) bool {
	if len(value) != 40 || value != strings.ToLower(value) {
		return false
	}
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded) == 20
}

func taskValidationRegressionCountsAreConsistent(receipt TaskValidationRegressionRunReceipt) bool {
	return !receipt.TimedOut && receipt.DiscoveredTests > 0 && receipt.ExecutedTests > 0 &&
		receipt.SkippedTests == 0 && receipt.SkippedTestEvents == 0 && receipt.ExecutedTests == receipt.DiscoveredTests &&
		receipt.PassedTests >= 0 && receipt.FailedTests >= 0 && receipt.PassedTests+receipt.FailedTests == receipt.ExecutedTests &&
		receipt.PassedTestEvents >= receipt.PassedTests && receipt.FailedTestEvents >= receipt.FailedTests &&
		((receipt.FailedTests == 0 && receipt.FailedTestEvents == 0 && receipt.FailureSignatureSHA256 == "") ||
			(receipt.FailedTests > 0 && receipt.FailedTestEvents > 0 && validSyncDigest(receipt.FailureSignatureSHA256)))
}

func taskValidationRegressionRunHasExactTestSet(receipt TaskValidationRegressionRunReceipt, expected int) bool {
	return taskValidationRegressionCountsAreConsistent(receipt) && receipt.DiscoveredTests == expected && receipt.ExecutedTests == expected
}

func validTaskValidationRegressionBaselineFailure(receipt TaskValidationRegressionRunReceipt, expectedFailureSHA256 string) bool {
	return receipt.ExitCode != 0 && receipt.FailedTests > 0 && receipt.FailureSignatureSHA256 == expectedFailureSHA256
}

func taskValidationRegressionIdentifier(value string, maxBytes int) bool {
	if value == "" || len(value) > maxBytes || strings.TrimSpace(value) != value {
		return false
	}
	for _, character := range value {
		if character < 0x21 || character > 0x7e {
			return false
		}
	}
	return true
}

// PendingTaskValidationReplayEvidence creates an explicit pending packet for
// a fix plan before durable check receipts are available. Missing check
// metadata is visible as unknown; it is never treated as an empty check set.
func PendingTaskValidationReplayEvidence(plan *task.Plan) *TaskValidationReplayEvidence {
	if plan == nil || plan.FixPlan == nil {
		return nil
	}
	return PendingTaskPlanStepReplayEvidence(plan)
}

// PendingTaskPlanStepReplayEvidence prepares the same typed check facts for a
// step-level DAG decision, including non-fix Tasks. It does not change the
// final-review policy or establish that any check has passed.
func PendingTaskPlanStepReplayEvidence(plan *task.Plan) *TaskValidationReplayEvidence {
	if plan == nil {
		return nil
	}
	evidence := &TaskValidationReplayEvidence{State: TaskValidationReplayPending, PlanRevision: plan.Revision, Checks: make([]TaskValidationReplayCheckEvidence, 0)}
	for _, step := range plan.Steps {
		if step.VerificationCheck == nil {
			if step.VerificationApplicability != task.PlanVerificationApplicabilityNotApplicable {
				evidence.PlanStepsWithoutChecks = append(evidence.PlanStepsWithoutChecks, step.ID)
			}
			continue
		}
		check := TaskValidationReplayCheckEvidence{CheckID: step.ID, Status: TaskValidationReplayPending,
			Kind: step.VerificationCheck.Kind, Basis: step.VerificationCheck.Basis,
			WorkingDirectory:          step.VerificationCheck.WorkingDirectory,
			ScopeMode:                 step.VerificationCheck.ScopeMode,
			CoveragePaths:             append([]string(nil), step.VerificationCheck.CoveragePaths...),
			Selectors:                 append([]string(nil), step.VerificationCheck.Selectors...),
			RequirementIDs:            append([]task.PlanVerificationRequirementID(nil), step.VerificationCheck.RequirementIDs...),
			RequirementSourceVerified: step.VerificationCheck.Basis == task.PlanVerificationCheckRiskSelected}
		if step.VerificationCheck.RequirementSource != nil {
			source := *step.VerificationCheck.RequirementSource
			if source.WorkspaceRevision != nil {
				revision := *source.WorkspaceRevision
				source.WorkspaceRevision = &revision
			}
			check.RequirementSource = &source
		}
		evidence.Checks = append(evidence.Checks, check)
	}
	return evidence
}

// EvaluateTaskValidationPlanReplay derives H07 from a current plan and the
// latest durable operation fact for each typed check. It returns FAIL for a
// verified applicable failing check, PASS only when every declared check
// passed on one unchanged Task Workspace snapshot, each runner coverage
// receipt matches its declared scope, an independent completeness and
// semantic-attestation fact covers the full requirement set, and
// final-snapshot identity is independently verified. Confirming a candidate
// manifest digest alone is not a completeness or semantic attestation.
// Missing facts remain PENDING.
func EvaluateTaskValidationPlanReplay(plan task.Plan, evidence *TaskValidationReplayEvidence) TaskValidationReplayState {
	if plan.Validate() != nil || plan.FixPlan == nil || evidence == nil || evidence.PlanRevision != plan.Revision {
		return TaskValidationReplayPending
	}
	type expectedCheck struct {
		stepID string
		check  task.PlanVerificationCheck
	}
	expected := make([]expectedCheck, 0, len(plan.Steps))
	expectedByID := make(map[string]task.PlanVerificationCheck, len(plan.Steps))
	unresolvedApplicability := make([]string, 0)
	for _, step := range plan.Steps {
		if step.VerificationCheck == nil {
			if step.VerificationApplicability != task.PlanVerificationApplicabilityNotApplicable {
				unresolvedApplicability = append(unresolvedApplicability, step.ID)
			}
			continue
		}
		if step.VerificationApplicability == task.PlanVerificationApplicabilityNotApplicable {
			return TaskValidationReplayPending
		}
		expected = append(expected, expectedCheck{stepID: step.ID, check: *step.VerificationCheck})
		expectedByID[step.ID] = *step.VerificationCheck
	}
	if len(expected) == 0 {
		return TaskValidationReplayPending
	}
	// An implementation-only step must be explicitly marked not_applicable.
	// Missing applicability remains unknown for legacy plans and cannot close
	// H07. Keep that uncertainty, but still inspect independently bound check
	// receipts so a verified applicable failure can be reported as FAIL.
	unresolvedPlanEvidence := !equalReplayStepIDs(unresolvedApplicability, evidence.PlanStepsWithoutChecks) || len(unresolvedApplicability) != 0
	provided := make(map[string]TaskValidationReplayCheckEvidence, len(evidence.Checks))
	for _, check := range evidence.Checks {
		if _, duplicate := provided[check.CheckID]; duplicate {
			return TaskValidationReplayPending
		}
		if _, exists := expectedByID[check.CheckID]; !exists {
			return TaskValidationReplayPending
		}
		provided[check.CheckID] = check
	}

	hasUnknown, hasFailure := len(provided) != len(expected) || unresolvedPlanEvidence, false
	var sharedWorkspaceID, sharedViewID, sharedManifest string
	var sharedBindingVersion int64
	var sharedHostID, sharedHostInstanceID, sharedInputManifest string
	var sharedHostGeneration, sharedControlVersion, sharedInputRevision int64
	for _, item := range expected {
		fact, exists := provided[item.stepID]
		if !exists || !validTaskValidationReplayCheckIdentity(plan, item.stepID, item.check, fact) {
			hasUnknown = true
			continue
		}
		if item.check.Basis == task.PlanVerificationCheckRequired && !fact.RequirementSourceVerified {
			hasUnknown = true
			continue
		}
		switch fact.Status {
		case TaskValidationReplayFail:
			if (fact.ExitCode != 0 || fact.TimedOut) &&
				taskValidationFinalWorkspaceSnapshotProofMatchesCheck(evidence.FinalWorkspaceSnapshotProof, fact) {
				hasFailure = true
			} else {
				hasUnknown = true
			}
		case TaskValidationReplayPass:
			if !fact.ActualCoverageVerified || fact.ExitCode != 0 || fact.TimedOut || !validSyncDigest(fact.WorkspaceSnapshotSHA256Before) ||
				fact.WorkspaceSnapshotSHA256Before != fact.WorkspaceSnapshotSHA256After {
				hasUnknown = true
				continue
			}
			if sharedWorkspaceID == "" {
				sharedWorkspaceID, sharedViewID, sharedManifest = fact.WorkspaceID, fact.WorkspaceViewID, fact.WorkspaceSnapshotSHA256Before
				sharedBindingVersion = fact.WorkspaceBindingVersion
				sharedHostID, sharedHostGeneration, sharedHostInstanceID = fact.HostID, fact.HostRuntimeGeneration, fact.HostRuntimeInstanceID
				sharedControlVersion, sharedInputRevision, sharedInputManifest = fact.HostControlVersion, fact.InputRevision, fact.InputManifestSHA256
			} else if sharedWorkspaceID != fact.WorkspaceID || sharedViewID != fact.WorkspaceViewID ||
				sharedManifest != fact.WorkspaceSnapshotSHA256Before || sharedBindingVersion != fact.WorkspaceBindingVersion ||
				sharedHostID != fact.HostID ||
				sharedHostGeneration != fact.HostRuntimeGeneration || sharedHostInstanceID != fact.HostRuntimeInstanceID ||
				sharedControlVersion != fact.HostControlVersion || sharedInputRevision != fact.InputRevision ||
				sharedInputManifest != fact.InputManifestSHA256 {
				hasUnknown = true
			}
		default:
			hasUnknown = true
		}
	}
	if hasFailure {
		return TaskValidationReplayFail
	}
	if hasUnknown {
		return TaskValidationReplayPending
	}
	// Matching receipts prove only that the plan's declared checks ran. They
	// do not prove that the plan captured every explicit user/project
	// requirement (for example, a requested full suite omitted by the plan).
	if !evidence.RequirementSetVerified || !evidence.FinalWorkspaceSnapshotVerified ||
		!TaskValidationFinalWorkspaceSnapshotProofMatchesChecks(evidence.FinalWorkspaceSnapshotProof, evidence.Checks) {
		return TaskValidationReplayPending
	}
	return TaskValidationReplayPass
}

func equalReplayStepIDs(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

func validTaskValidationReplayCheckIdentity(plan task.Plan, checkID string, check task.PlanVerificationCheck,
	fact TaskValidationReplayCheckEvidence) bool {
	commandDigest, checkDigest, coverageDigest, ok := taskValidationPlanCheckDigests(check)
	if !ok {
		return false
	}
	expectedCheckBytes, expectedErr := json.Marshal(check)
	providedCheck := task.PlanVerificationCheck{Kind: fact.Kind, Basis: fact.Basis, Command: check.Command,
		WorkingDirectory: fact.WorkingDirectory,
		ScopeMode:        fact.ScopeMode, CoveragePaths: fact.CoveragePaths, Selectors: fact.Selectors,
		RequirementIDs: fact.RequirementIDs, RequirementSource: fact.RequirementSource}
	providedCheckBytes, providedErr := json.Marshal(providedCheck)
	return expectedErr == nil && providedErr == nil && bytes.Equal(expectedCheckBytes, providedCheckBytes) &&
		fact.CheckID == checkID && fact.TaskRevision == plan.TaskRevision && fact.PlanRevision == plan.Revision &&
		fact.RunSequence > 0 && fact.TaskID != "" && fact.OperationID != "" && fact.CallID != "" &&
		fact.CommandSHA256 == commandDigest && fact.CheckSHA256 == checkDigest && fact.CoverageSHA256 == coverageDigest &&
		fact.RequestSHA256 != "" && validSyncDigest(fact.RequestSHA256) &&
		fact.WorkspaceID != "" && validRuntimeWorkspaceID(fact.WorkspaceID) && fact.WorkspaceBindingVersion > 0 &&
		fact.WorkspaceCheckpointRevision >= 0 && taskWorkspaceViewIDPattern.MatchString(fact.WorkspaceViewID) &&
		(fact.WorkspaceManifestSHA256Before == "" || validSyncDigest(fact.WorkspaceManifestSHA256Before)) &&
		(fact.WorkspaceManifestSHA256After == "" || validSyncDigest(fact.WorkspaceManifestSHA256After)) &&
		validSyncDigest(fact.WorkspaceSnapshotSHA256Before) && validSyncDigest(fact.WorkspaceSnapshotSHA256After) &&
		domain.ValidHostID(fact.HostID) && fact.HostRuntimeGeneration > 0 && validReplayRuntimeInstanceID(fact.HostRuntimeInstanceID) &&
		fact.HostControlVersion >= 0 && fact.InputRevision >= 0 && fact.WorkspaceCheckpointRevision >= fact.InputRevision &&
		validSyncDigest(fact.InputManifestSHA256)
}

// ValidTaskValidationFinalWorkspaceSnapshotProof validates the proof's basic
// identity and binds it to the exact active review claim. The Store performs
// the authoritative Task/Host/operation comparisons in the completion tx.
func ValidTaskValidationFinalWorkspaceSnapshotProof(claim TaskValidationReviewClaim,
	proof *TaskValidationFinalWorkspaceSnapshotProof) bool {
	return proof != nil && ValidTaskValidationReviewClaim(claim) && ValidTaskValidationReviewClaim(proof.Claim) &&
		sameTaskValidationReviewClaim(claim, proof.Claim) && proof.TaskID == claim.TaskID &&
		proof.TaskRevision == claim.TaskRevision && domain.ValidHostID(proof.HostID) && proof.RuntimeGeneration > 0 &&
		validReplayRuntimeInstanceID(proof.RuntimeInstanceID) && proof.ControlVersion >= 0 &&
		domain.ValidWorkspaceID(proof.WorkspaceID) && proof.BindingVersion > 0 && proof.InputRevision >= 0 &&
		proof.WorkspaceCheckpointRevision >= proof.InputRevision && validSyncDigest(proof.InputManifestSHA256) &&
		taskWorkspaceViewIDPattern.MatchString(proof.ViewID) && validSyncDigest(proof.SnapshotSHA256)
}

// TaskValidationFinalWorkspaceSnapshotProofMatchesReplay accepts only a
// current, independently read snapshot that matches the database-owned Task,
// Host and every typed check receipt. Runtime response identity by itself is
// never enough to verify the final snapshot.
func TaskValidationFinalWorkspaceSnapshotProofMatchesReplay(claim TaskValidationReviewClaim,
	baseline TaskValidationReplaySnapshotBaseline, checks []TaskValidationReplayCheckEvidence,
	proof *TaskValidationFinalWorkspaceSnapshotProof) bool {
	return TaskValidationFinalWorkspaceSnapshotProofMatchesBaseline(claim, baseline, proof) &&
		TaskValidationFinalWorkspaceSnapshotProofMatchesChecks(proof, checks)
}

// TaskValidationFinalWorkspaceSnapshotProofMatchesBaseline validates the
// current snapshot independently of whether its checks have completed.
func TaskValidationFinalWorkspaceSnapshotProofMatchesBaseline(claim TaskValidationReviewClaim,
	baseline TaskValidationReplaySnapshotBaseline, proof *TaskValidationFinalWorkspaceSnapshotProof) bool {
	if !ValidTaskValidationFinalWorkspaceSnapshotProof(claim, proof) ||
		baseline.OwnerID != claim.OwnerID || baseline.InitiatorID != claim.InitiatorID ||
		baseline.ConversationID != claim.ConversationID || baseline.TaskID != claim.TaskID ||
		baseline.TaskRevision != claim.TaskRevision || baseline.HostState != "running" || baseline.HostControlState != "ai" ||
		baseline.HostID != proof.HostID || baseline.HostRuntimeGeneration != proof.RuntimeGeneration ||
		baseline.HostRuntimeInstanceID != proof.RuntimeInstanceID || baseline.HostControlVersion != proof.ControlVersion ||
		baseline.WorkspaceID != proof.WorkspaceID || baseline.InputRevision != proof.InputRevision ||
		baseline.WorkspaceCheckpointRevision != proof.WorkspaceCheckpointRevision ||
		baseline.InputManifestSHA256 != proof.InputManifestSHA256 {
		return false
	}
	return true
}

// TaskValidationFinalWorkspaceSnapshotProofMatchesChecks binds every passed
// typed check to one exact runtime view and final manifest digest.
func TaskValidationFinalWorkspaceSnapshotProofMatchesChecks(proof *TaskValidationFinalWorkspaceSnapshotProof,
	checks []TaskValidationReplayCheckEvidence) bool {
	if proof == nil || !ValidTaskValidationFinalWorkspaceSnapshotProof(proof.Claim, proof) || len(checks) == 0 {
		return false
	}
	for _, check := range checks {
		if check.Status != TaskValidationReplayPass || !taskValidationFinalWorkspaceSnapshotProofMatchesCheck(proof, check) {
			return false
		}
	}
	return true
}

func taskValidationFinalWorkspaceSnapshotProofMatchesCheck(proof *TaskValidationFinalWorkspaceSnapshotProof,
	check TaskValidationReplayCheckEvidence) bool {
	return proof != nil && ValidTaskValidationFinalWorkspaceSnapshotProof(proof.Claim, proof) && check.CandidatePublicationVerified &&
		check.TaskID == proof.Claim.TaskID && check.TaskRevision == proof.Claim.TaskRevision &&
		check.HostID == proof.HostID && check.HostRuntimeGeneration == proof.RuntimeGeneration &&
		check.HostRuntimeInstanceID == proof.RuntimeInstanceID && check.HostControlVersion == proof.ControlVersion &&
		check.WorkspaceID == proof.WorkspaceID && check.WorkspaceBindingVersion == proof.BindingVersion &&
		check.InputRevision == proof.InputRevision && check.InputManifestSHA256 == proof.InputManifestSHA256 &&
		check.WorkspaceCheckpointRevision >= proof.InputRevision && check.WorkspaceCheckpointRevision <= proof.WorkspaceCheckpointRevision &&
		check.WorkspaceViewID == proof.ViewID &&
		validSyncDigest(check.WorkspaceSnapshotSHA256Before) &&
		check.WorkspaceSnapshotSHA256Before == check.WorkspaceSnapshotSHA256After &&
		check.WorkspaceSnapshotSHA256After == proof.SnapshotSHA256
}

func sameTaskValidationReviewClaim(left, right TaskValidationReviewClaim) bool {
	return left.OwnerID == right.OwnerID && left.InitiatorID == right.InitiatorID &&
		left.ConversationID == right.ConversationID && left.TaskID == right.TaskID &&
		left.TaskRevision == right.TaskRevision && left.ResultEventSequence == right.ResultEventSequence &&
		bytes.Equal(left.ResultSHA256, right.ResultSHA256) && left.ClaimGeneration == right.ClaimGeneration &&
		left.LeaseOwner == right.LeaseOwner && left.LeaseExpiresAt.Equal(right.LeaseExpiresAt)
}

func validReplayRuntimeInstanceID(value string) bool {
	if value == "" || len(value) > 128 || strings.TrimSpace(value) != value {
		return false
	}
	for _, character := range value {
		if character < 0x21 || character > 0x7e {
			return false
		}
	}
	return true
}
