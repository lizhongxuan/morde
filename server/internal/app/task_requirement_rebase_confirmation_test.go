package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"morde/server/internal/domain/task"
)

func TestRequirementRebaseConfirmationIsPerItemAndRevisionFenced(t *testing.T) {
	current, previous, taskValue, sequence := taskRequirementRebaseConfirmationFixture(t)
	confirmedAt := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	firstID := previous.RequirementManifest.Obligations[0].ID
	secondID := previous.RequirementManifest.Obligations[1].ID

	build := func(confirmed map[task.PlanVerificationRequirementID]time.Time) TaskDetails {
		t.Helper()
		review, err := BuildTaskRequirementRebaseReview(taskValue.ID, taskValue.OwnerID, taskValue.Authorization.Version,
			&current, &previous, sequence, confirmed)
		if err != nil {
			t.Fatalf("build current rebase review: %v", err)
		}
		return TaskDetails{Task: taskValue, Plan: &current, PreviousRevisionPlan: &previous,
			PlanEventSequence: &sequence, RequirementRebaseReview: review}
	}
	if !cloudDSHTaskPlanRequirementRebasePending(build(nil)) {
		t.Fatal("unconfirmed redo/remove items were not pending")
	}
	if !cloudDSHTaskPlanRequirementRebasePending(build(map[task.PlanVerificationRequirementID]time.Time{firstID: confirmedAt})) {
		t.Fatal("confirming one prior item incorrectly released the other item")
	}
	if cloudDSHTaskPlanRequirementRebasePending(build(map[task.PlanVerificationRequirementID]time.Time{
		firstID: confirmedAt, secondID: confirmedAt,
	})) {
		t.Fatal("all exact per-item confirmations did not clear the pending gate")
	}

	staleAuthorization := build(map[task.PlanVerificationRequirementID]time.Time{firstID: confirmedAt, secondID: confirmedAt})
	staleAuthorization.Task.Authorization.Version++
	if !cloudDSHTaskPlanRequirementRebasePending(staleAuthorization) {
		t.Fatal("a receipt from the prior authorization version remained valid")
	}
	staleEvent := build(map[task.PlanVerificationRequirementID]time.Time{firstID: confirmedAt, secondID: confirmedAt})
	sequence++
	staleEvent.PlanEventSequence = &sequence
	if !cloudDSHTaskPlanRequirementRebasePending(staleEvent) {
		t.Fatal("a receipt from a prior plan event remained valid")
	}
}

func TestUnconfirmedRequirementRebaseBlocksToolBeforeSideEffect(t *testing.T) {
	store, broker, current := newBriefPlanBroker(t)
	plan, previous, _, sequence := taskRequirementRebaseConfirmationFixture(t)
	revision, desiredRevision := int64(1), int64(1)
	current.CurrentRevision, current.DesiredRevision = &revision, &desiredRevision
	store.details.Task = current
	store.details.Plan = &plan
	store.details.PreviousRevisionPlan = &previous
	store.details.PlanEventSequence = &sequence
	review, err := BuildTaskRequirementRebaseReview(current.ID, current.OwnerID, current.Authorization.Version,
		&plan, &previous, sequence, nil)
	if err != nil {
		t.Fatal(err)
	}
	store.details.RequirementRebaseReview = review
	call := briefPlanCall(current, "unconfirmed-rebase-write", `{"workspace_id":"w1234567","command":"touch should-not-run"}`)
	call.Name = runtimeToolShellExec
	result, err := broker.Execute(context.Background(), current, call)
	if err != nil || result.Status != AgentToolFailed || !strings.Contains(result.Output, "requirement_rebase") ||
		len(store.committedTaskProgress) != 0 {
		t.Fatalf("unconfirmed side effect crossed the Broker gate: result=%#v err=%v progress=%d",
			result, err, len(store.committedTaskProgress))
	}
}

func taskRequirementRebaseConfirmationFixture(t *testing.T) (task.Plan, task.Plan, task.Task, int64) {
	t.Helper()
	previous := harnessBindingPlan(t)
	previous.TaskRevision = 0
	previous.Revision = 1
	priorFirst := previous.RequirementManifest.Obligations[0]
	priorSecond := priorFirst
	priorSecond.Statement = "The second required regression also passes."
	priorSecond.Source.MessageID = "m7654321"
	priorSecond.Source.ContentSHA256 = requirementRebaseTestSourceDigest("second explicit requirement")
	priorSecond.ID = ""
	priorSecond.Ref = ""
	priorSecondID, err := priorSecond.CanonicalID()
	if err != nil {
		t.Fatalf("canonicalize second prior requirement: %v", err)
	}
	priorSecond.ID = task.PlanVerificationRequirementID(priorSecondID)
	previous.RequirementManifest.Obligations = append(previous.RequirementManifest.Obligations, priorSecond)
	previous.Steps[1].VerificationCheck.RequirementIDs = append(previous.Steps[1].VerificationCheck.RequirementIDs, priorSecond.ID)
	previous.RequirementManifest.Digest, err = previous.RequirementManifestDigest()
	if err != nil || previous.Validate() != nil {
		t.Fatalf("validate two-item prior plan: digest=%q err=%v", previous.RequirementManifest.Digest, err)
	}

	current := harnessBindingPlan(t)
	current.TaskRevision = 1
	current.Revision = 2
	currentObligation := current.RequirementManifest.Obligations[0]
	currentObligation.Statement = "The updated required regression passes."
	currentObligation.Source = task.PlanVerificationRequirementSource{Kind: task.PlanVerificationRequirementUserMessage,
		MessageID: "m9999999", ContentSHA256: requirementRebaseTestSourceDigest("current task input")}
	currentObligation.ID = ""
	currentObligation.Ref = ""
	currentID, err := currentObligation.CanonicalID()
	if err != nil {
		t.Fatalf("canonicalize current requirement: %v", err)
	}
	currentObligation.ID = task.PlanVerificationRequirementID(currentID)
	current.RequirementManifest.Obligations = []task.PlanVerificationObligation{currentObligation}
	current.Steps[1].VerificationCheck.RequirementIDs = []task.PlanVerificationRequirementID{currentObligation.ID}
	current.RequirementManifest.Digest, err = current.RequirementManifestDigest()
	if err != nil {
		t.Fatalf("digest current requirement manifest: %v", err)
	}
	priorDigest, err := previous.RequirementManifestDigest()
	if err != nil {
		t.Fatal(err)
	}
	current.RequirementRebase = &task.PlanRequirementRebase{Version: 1, PriorTaskRevision: previous.TaskRevision,
		PriorPlanRevision: previous.Revision, PriorManifestSHA256: priorDigest,
		Dispositions: []task.PlanRequirementRebaseDisposition{
			{PriorRequirementID: priorFirst.ID, Action: task.PlanRequirementRebaseRedo,
				CurrentRequirementIDs: []task.PlanVerificationRequirementID{currentObligation.ID}},
			{PriorRequirementID: priorSecond.ID, Action: task.PlanRequirementRebaseRemove,
				CurrentRequirementIDs: []task.PlanVerificationRequirementID{}},
		}}
	if err := current.Validate(); err != nil {
		t.Fatalf("validate current rebase plan: %v", err)
	}
	revision, desiredRevision := int64(1), int64(1)
	taskValue := task.Task{ID: "q1234567", OwnerID: "u1234567", CurrentRevision: &revision, DesiredRevision: &desiredRevision,
		Authorization: task.Authorization{Version: 7}}
	return current, previous, taskValue, 19
}

func requirementRebaseTestSourceDigest(value string) string {
	digest := sha256.Sum256([]byte(value))
	return hex.EncodeToString(digest[:])
}
