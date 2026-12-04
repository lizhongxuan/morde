package postgres

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"

	"morde/server/internal/domain/task"
)

func TestValidateCloudDSHTaskPlanRebaseAgainstPersistedPreviousPlan(t *testing.T) {
	previous := postgresRebasePlan(t, 0, 2, "m1234567", "The required regression test passes.")
	current := postgresRebasePlan(t, 1, 1, "m7654321", "The required regression test passes.")
	current.RequirementRebase = &task.PlanRequirementRebase{Version: 1, PriorTaskRevision: previous.TaskRevision,
		PriorPlanRevision: previous.Revision, PriorManifestSHA256: previous.RequirementManifest.Digest,
		Dispositions: []task.PlanRequirementRebaseDisposition{{PriorRequirementID: previous.RequirementManifest.Obligations[0].ID,
			Action:                task.PlanRequirementRebasePreserve,
			CurrentRequirementIDs: []task.PlanVerificationRequirementID{current.RequirementManifest.Obligations[0].ID}}}}

	if err := validateCloudDSHTaskPlanRebaseAgainstPrevious(current, &previous); err != nil {
		t.Fatalf("valid persisted rebase was rejected: %v", err)
	}
	missing := current
	missing.RequirementRebase = nil
	if err := validateCloudDSHTaskPlanRebaseAgainstPrevious(missing, &previous); err == nil {
		t.Fatal("missing persisted rebase was accepted")
	}
	wrongDigest := current
	wrongRebase := *current.RequirementRebase
	wrongRebase.PriorManifestSHA256 = strings.Repeat("0", 64)
	wrongDigest.RequirementRebase = &wrongRebase
	if err := validateCloudDSHTaskPlanRebaseAgainstPrevious(wrongDigest, &previous); err == nil {
		t.Fatal("rebase with a forged previous manifest digest was accepted")
	}
	omitted := current
	omittedRebase := *current.RequirementRebase
	omittedRebase.Dispositions = nil
	omitted.RequirementRebase = &omittedRebase
	if err := validateCloudDSHTaskPlanRebaseAgainstPrevious(omitted, &previous); err == nil {
		t.Fatal("rebase that omitted the previous requirement was accepted")
	}
	changed := postgresRebasePlan(t, 1, 1, "m7654321", "A different test passes.")
	changed.RequirementRebase = &task.PlanRequirementRebase{Version: 1, PriorTaskRevision: previous.TaskRevision,
		PriorPlanRevision: previous.Revision, PriorManifestSHA256: previous.RequirementManifest.Digest,
		Dispositions: []task.PlanRequirementRebaseDisposition{{PriorRequirementID: previous.RequirementManifest.Obligations[0].ID,
			Action:                task.PlanRequirementRebasePreserve,
			CurrentRequirementIDs: []task.PlanVerificationRequirementID{changed.RequirementManifest.Obligations[0].ID}}}}
	if err := validateCloudDSHTaskPlanRebaseAgainstPrevious(changed, &previous); err == nil {
		t.Fatal("changed obligation was accepted as preserved")
	}
	changed.RequirementRebase.Dispositions[0].Action = task.PlanRequirementRebaseRedo
	if err := validateCloudDSHTaskPlanRebaseAgainstPrevious(changed, &previous); err != nil {
		t.Fatalf("explicitly redone obligation was rejected: %v", err)
	}
	if err := validateCloudDSHTaskPlanRebaseAgainstPrevious(current, nil); err == nil {
		t.Fatal("rebase without a persisted previous plan was accepted")
	}
	withoutPreviousRequirements := previous
	withoutPreviousRequirements.RequirementManifest = nil
	if err := validateCloudDSHTaskPlanRebaseAgainstPrevious(current, &withoutPreviousRequirements); err == nil {
		t.Fatal("rebase was accepted when the prior plan had no candidate manifest")
	}
}

func postgresRebasePlan(t *testing.T, taskRevision, planRevision int64, messageID, statement string) task.Plan {
	t.Helper()
	contentDigest := sha256.Sum256([]byte("source:" + messageID))
	obligation := task.PlanVerificationObligation{Statement: statement, Kind: task.PlanVerificationCheckTest,
		ScopeMode: task.PlanVerificationScopeTargeted, CoveragePaths: []string{"server"}, Selectors: []string{"TestRevision"},
		Source: task.PlanVerificationRequirementSource{Kind: task.PlanVerificationRequirementUserMessage,
			MessageID: messageID, ContentSHA256: hex.EncodeToString(contentDigest[:])}}
	id, err := obligation.CanonicalID()
	if err != nil {
		t.Fatalf("canonicalize requirement: %v", err)
	}
	obligation.ID = task.PlanVerificationRequirementID(id)
	plan := task.Plan{TaskRevision: taskRevision, Revision: planRevision, Goal: "Implement the requested change",
		Scope: "server package", VerificationMethod: "run the required regression test", CostEstimateState: "unknown",
		Steps: []task.PlanStep{{ID: "verify", Title: "Run the required test", Status: task.PlanStepPending,
			CompletionCriteria: []string{"the required test passes"}, VerificationApplicability: task.PlanVerificationApplicabilityCheck,
			VerificationCheck: &task.PlanVerificationCheck{Kind: task.PlanVerificationCheckTest,
				Basis: task.PlanVerificationCheckRequired, Command: "go test ./server", ScopeMode: obligation.ScopeMode,
				CoveragePaths: obligation.CoveragePaths, Selectors: obligation.Selectors,
				RequirementIDs: []task.PlanVerificationRequirementID{obligation.ID}}}},
		RequirementManifest: &task.PlanVerificationRequirementManifest{Version: 1, Obligations: []task.PlanVerificationObligation{obligation}}}
	digest, err := plan.RequirementManifestDigest()
	if err != nil {
		t.Fatalf("digest requirement manifest: %v", err)
	}
	plan.RequirementManifest.Digest = digest
	if err := plan.Validate(); err != nil {
		t.Fatalf("validate plan: %v", err)
	}
	return plan
}
