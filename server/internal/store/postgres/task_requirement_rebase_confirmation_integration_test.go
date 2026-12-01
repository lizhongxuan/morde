package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"reflect"
	"testing"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
)

func TestPostgresTaskRequirementRebaseConfirmationIsPerItemAndInvalidatesOnPlanChange(t *testing.T) {
	f := newAgentLifecycleFixture(t)
	ctx := context.Background()
	lease, replayed, err := f.service.Start(ctx, f.request)
	if err != nil || replayed {
		t.Fatalf("start Agent instance: replayed=%t err=%v", replayed, err)
	}
	initial, err := f.store.GetTask(ctx, lease.Fence.TaskID, lease.Fence.OwnerID)
	if err != nil || initial.Task.CurrentRevision == nil || *initial.Task.CurrentRevision != 0 {
		t.Fatalf("load initial Task revision: task=%+v err=%v", initial.Task, err)
	}
	previous := postgresRebasePlan(t, 0, 1, "m1234567", "The first required regression passes.")
	secondPrior := previous.RequirementManifest.Obligations[0]
	secondPrior.Statement = "The second required regression passes."
	secondPrior.Source.MessageID = "m7654321"
	secondSourceDigest := sha256.Sum256([]byte("second prior source"))
	secondPrior.Source.ContentSHA256 = hex.EncodeToString(secondSourceDigest[:])
	secondPrior.ID, secondPrior.Ref = "", ""
	secondID, err := secondPrior.CanonicalID()
	if err != nil {
		t.Fatalf("canonicalize second prior requirement: %v", err)
	}
	secondPrior.ID = task.PlanVerificationRequirementID(secondID)
	previous.RequirementManifest.Obligations = append(previous.RequirementManifest.Obligations, secondPrior)
	previous.Steps[0].VerificationCheck.RequirementIDs = append(previous.Steps[0].VerificationCheck.RequirementIDs, secondPrior.ID)
	previous.RequirementManifest.Digest, err = previous.RequirementManifestDigest()
	if err != nil || previous.Validate() != nil {
		t.Fatalf("validate two-item prior plan: digest=%q err=%v", previous.RequirementManifest.Digest, err)
	}
	priorProgress := postgresCloudDSHTaskPlanProgress(t, initial.Task, lease.Fence, previous,
		"rebase-confirm-prior", mustID(t, domain.NewStepID), 1)
	if _, err := f.store.CommitTaskProgress(ctx, priorProgress); err != nil {
		t.Fatalf("persist prior requirements: %v", err)
	}
	if _, err := f.store.pool.Exec(ctx, `UPDATE tasks SET current_revision=1,desired_revision=1 WHERE id=$1 AND current_revision=0 AND desired_revision=0`,
		lease.Fence.TaskID); err != nil {
		t.Fatalf("advance fixture to revised Task input: %v", err)
	}
	currentDetails, err := f.store.GetTask(ctx, lease.Fence.TaskID, lease.Fence.OwnerID)
	if err != nil || currentDetails.Task.CurrentRevision == nil || currentDetails.PreviousRevisionPlan == nil {
		t.Fatalf("load revised Task: task=%+v previous=%+v err=%v", currentDetails.Task, currentDetails.PreviousRevisionPlan, err)
	}
	current := postgresRebasePlan(t, 1, 1, "m9999999", "The updated required regression passes.")
	firstPrior := previous.RequirementManifest.Obligations[0]
	current.RequirementRebase = &task.PlanRequirementRebase{Version: 1, PriorTaskRevision: previous.TaskRevision,
		PriorPlanRevision: previous.Revision, PriorManifestSHA256: previous.RequirementManifest.Digest,
		Dispositions: []task.PlanRequirementRebaseDisposition{
			{PriorRequirementID: firstPrior.ID, Action: task.PlanRequirementRebaseRedo,
				CurrentRequirementIDs: []task.PlanVerificationRequirementID{current.RequirementManifest.Obligations[0].ID}},
			{PriorRequirementID: secondPrior.ID, Action: task.PlanRequirementRebaseRemove,
				CurrentRequirementIDs: []task.PlanVerificationRequirementID{}},
		}}
	if err := current.Validate(); err != nil {
		t.Fatalf("validate current two-item rebase: %v", err)
	}
	currentProgress := postgresCloudDSHTaskPlanProgress(t, currentDetails.Task, lease.Fence, current,
		"rebase-confirm-current", mustID(t, domain.NewStepID), 2)
	currentEvent, err := f.store.CommitTaskProgress(ctx, currentProgress)
	if err != nil {
		t.Fatalf("persist current rebase: %v", err)
	}
	projected, err := f.store.GetTask(ctx, lease.Fence.TaskID, lease.Fence.OwnerID)
	if err != nil || projected.RequirementRebaseReview == nil || len(projected.RequirementRebaseReview.Dispositions) != 2 {
		t.Fatalf("load per-item review projection: review=%+v err=%v", projected.RequirementRebaseReview, err)
	}
	firstReview := projected.RequirementRebaseReview.Dispositions[0]
	secondReview := projected.RequirementRebaseReview.Dispositions[1]
	if firstReview.Action != task.PlanRequirementRebaseRedo || secondReview.Action != task.PlanRequirementRebaseRemove ||
		!firstReview.RequiresConfirmation || !secondReview.RequiresConfirmation || firstReview.Confirmed || secondReview.Confirmed {
		t.Fatalf("initial per-item confirmation status is wrong: first=%+v second=%+v", firstReview, secondReview)
	}
	firstCommand := taskRequirementRebaseConfirmationCommand(projected, firstReview, "rebase-item-confirm-first")
	confirmedFirst, err := f.store.ConfirmTaskRequirementRebaseDisposition(ctx, firstCommand)
	if err != nil || confirmedFirst.PriorRequirementID != firstReview.PriorRequirementID ||
		confirmedFirst.DispositionDigest != firstReview.DispositionDigest {
		t.Fatalf("confirm first rebase item: receipt=%+v err=%v", confirmedFirst, err)
	}
	replayedReceipt, replayErr := f.store.ConfirmTaskRequirementRebaseDisposition(ctx, firstCommand)
	if replayErr != nil || !reflect.DeepEqual(replayedReceipt, confirmedFirst) {
		t.Fatalf("replay exact item confirmation: original=%+v replay=%+v err=%v", confirmedFirst, replayedReceipt, replayErr)
	}
	wrongItem := firstCommand
	wrongItem.PriorRequirementID = secondReview.PriorRequirementID
	wrongItem.IdempotencyKey = "rebase-item-confirm-wrong"
	if _, err := f.store.ConfirmTaskRequirementRebaseDisposition(ctx, wrongItem); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("one item's digest confirmed a different item: %v", err)
	}
	if err := assertTaskRequirementRebaseDispatchBlocked(ctx, f.store, projected.Task, domain.CodeConflict); err != nil {
		t.Fatalf("per-item dispatch fence after only one confirmation: %v", err)
	}
	if err := assertTaskRequirementRebaseCompletionBlocked(ctx, f.store, projected.Task, domain.CodeInvalidState); err != nil {
		t.Fatalf("completion fence after only one confirmation: %v", err)
	}

	// A later plan event changes the strong disposition fence; the old receipt
	// remains historical and cannot confirm the new event.
	updated := current
	updated.Revision = 2
	updated.RequirementManifest = &task.PlanVerificationRequirementManifest{Version: 1,
		Obligations: append([]task.PlanVerificationObligation(nil), current.RequirementManifest.Obligations...)}
	updatedDigest, err := updated.RequirementManifestDigest()
	if err != nil {
		t.Fatal(err)
	}
	updated.RequirementManifest.Digest = updatedDigest
	updatedProgress := postgresCloudDSHTaskPlanProgress(t, projected.Task, lease.Fence, updated,
		"rebase-confirm-current-update", mustID(t, domain.NewStepID), 3)
	updatedEvent, err := f.store.CommitTaskProgress(ctx, updatedProgress)
	if err != nil || updatedEvent.Sequence <= currentEvent.Sequence {
		t.Fatalf("persist plan update for stale-fence check: event=%+v err=%v", updatedEvent, err)
	}
	if _, err := f.store.ConfirmTaskRequirementRebaseDisposition(ctx, firstCommand); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("old event/revision receipt fence remained confirmable: %v", err)
	}
	projected, err = f.store.GetTask(ctx, lease.Fence.TaskID, lease.Fence.OwnerID)
	if err != nil || projected.RequirementRebaseReview == nil || projected.RequirementRebaseReview.PlanEventSequence != updatedEvent.Sequence {
		t.Fatalf("load new plan event review: review=%+v err=%v", projected.RequirementRebaseReview, err)
	}
	firstReview, secondReview = projected.RequirementRebaseReview.Dispositions[0], projected.RequirementRebaseReview.Dispositions[1]
	firstCommand = taskRequirementRebaseConfirmationCommand(projected, firstReview, "rebase-item-confirm-new-first")
	secondCommand := taskRequirementRebaseConfirmationCommand(projected, secondReview, "rebase-item-confirm-new-second")
	if _, err := f.store.ConfirmTaskRequirementRebaseDisposition(ctx, firstCommand); err != nil {
		t.Fatalf("confirm first item on new event: %v", err)
	}
	if _, err := f.store.ConfirmTaskRequirementRebaseDisposition(ctx, secondCommand); err != nil {
		t.Fatalf("confirm second item on new event: %v", err)
	}
	if err := assertTaskRequirementRebaseDispatchBlocked(ctx, f.store, projected.Task, ""); err != nil {
		t.Fatalf("dispatch fence after current confirmations: %v", err)
	}
	if err := assertTaskRequirementRebaseCompletionBlocked(ctx, f.store, projected.Task, ""); err != nil {
		t.Fatalf("completion fence after current confirmations: %v", err)
	}
}

func TestPostgresTaskRequirementRebaseDispatchRequiresLegacyManifestAttestation(t *testing.T) {
	f := newAgentLifecycleFixture(t)
	ctx := context.Background()
	lease, replayed, err := f.service.Start(ctx, f.request)
	if err != nil || replayed {
		t.Fatalf("start Agent instance: replayed=%t err=%v", replayed, err)
	}
	initial, err := f.store.GetTask(ctx, lease.Fence.TaskID, lease.Fence.OwnerID)
	if err != nil || initial.Task.CurrentRevision == nil || *initial.Task.CurrentRevision != 0 {
		t.Fatalf("load initial Task revision: task=%+v err=%v", initial.Task, err)
	}
	legacy := postgresRebasePlan(t, 0, 1, "m1234567", "The prior requirement is not represented by a manifest.")
	legacy.RequirementManifest = nil
	legacy.Steps[0].VerificationApplicability = ""
	legacy.Steps[0].VerificationCheck = nil
	priorProgress := postgresCloudDSHTaskPlanProgress(t, initial.Task, lease.Fence, legacy,
		"legacy-rebase-prior-plan", mustID(t, domain.NewStepID), 1)
	if _, err := f.store.CommitTaskProgress(ctx, priorProgress); err != nil {
		t.Fatalf("persist legacy prior plan: %v", err)
	}
	if _, err := f.store.pool.Exec(ctx, `UPDATE tasks SET current_revision=1,desired_revision=1 WHERE id=$1 AND current_revision=0 AND desired_revision=0`,
		lease.Fence.TaskID); err != nil {
		t.Fatalf("advance fixture to revised Task input: %v", err)
	}
	currentDetails, err := f.store.GetTask(ctx, lease.Fence.TaskID, lease.Fence.OwnerID)
	if err != nil || currentDetails.PreviousRevisionPlan == nil || currentDetails.PreviousRevisionPlan.RequirementManifest != nil {
		t.Fatalf("load legacy revised Task: previous=%+v err=%v", currentDetails.PreviousRevisionPlan, err)
	}
	current := postgresRebasePlan(t, 1, 1, "m9999999", "The replacement requirement needs explicit completeness attestation.")
	currentProgress := postgresCloudDSHTaskPlanProgress(t, currentDetails.Task, lease.Fence, current,
		"legacy-rebase-current-plan", mustID(t, domain.NewStepID), 2)
	if _, err := f.store.CommitTaskProgress(ctx, currentProgress); err != nil {
		t.Fatalf("persist replacement plan: %v", err)
	}
	projected, err := f.store.GetTask(ctx, lease.Fence.TaskID, lease.Fence.OwnerID)
	if err != nil || projected.Plan == nil || projected.PlanEventSequence == nil {
		t.Fatalf("load replacement plan: plan=%+v err=%v", projected.Plan, err)
	}
	if err := assertTaskRequirementRebaseDispatchBlocked(ctx, f.store, projected.Task, domain.CodeConflict); err != nil {
		t.Fatalf("legacy completeness dispatch fence without attestation: %v", err)
	}
	digest, err := projected.Plan.RequirementManifestDigest()
	if err != nil {
		t.Fatalf("digest replacement requirements: %v", err)
	}
	if _, err := f.store.ConfirmTaskRequirementManifest(ctx, app.TaskRequirementManifestConfirmationCommand{
		TaskID: projected.Task.ID, ActorUserID: projected.Task.OwnerID, ActorPrincipalKind: string(identity.KindSession),
		TaskRevision: *projected.Task.CurrentRevision, PlanRevision: projected.Plan.Revision,
		PlanEventSequence: *projected.PlanEventSequence, ManifestDigest: digest, RequirementsCompleteAttested: true,
		IdempotencyKey: "legacy-complete-manifest-confirm",
	}); err != nil {
		t.Fatalf("persist explicit completeness attestation: %v", err)
	}
	if err := assertTaskRequirementRebaseDispatchBlocked(ctx, f.store, projected.Task, ""); err != nil {
		t.Fatalf("legacy completeness dispatch fence after attestation: %v", err)
	}
}

func taskRequirementRebaseConfirmationCommand(details app.TaskDetails, item app.TaskRequirementRebaseDispositionReview,
	key string) app.TaskRequirementRebaseConfirmationCommand {
	return app.TaskRequirementRebaseConfirmationCommand{TaskID: details.Task.ID, ActorUserID: details.Task.OwnerID,
		ActorPrincipalKind: string(identity.KindSession), TaskRevision: itemFenceTaskRevision(details),
		PlanRevision: itemFencePlanRevision(details), PlanEventSequence: itemFenceEventSequence(details),
		PriorRequirementID: item.PriorRequirementID, DispositionDigest: item.DispositionDigest, IdempotencyKey: key}
}

func itemFenceTaskRevision(details app.TaskDetails) int64 {
	return details.RequirementRebaseReview.CurrentTaskRevision
}
func itemFencePlanRevision(details app.TaskDetails) int64 {
	return details.RequirementRebaseReview.CurrentPlanRevision
}
func itemFenceEventSequence(details app.TaskDetails) int64 {
	return details.RequirementRebaseReview.PlanEventSequence
}

func assertTaskRequirementRebaseDispatchBlocked(ctx context.Context, store *Store, current task.Task, want domain.ErrorCode) error {
	return store.WithTx(ctx, func(tx pgx.Tx) error {
		err := requireTaskRequirementRebaseConfirmationsForDispatch(ctx, tx, current)
		if want == "" && err == nil {
			return nil
		}
		if domain.CodeOf(err) != want {
			return fmt.Errorf("dispatch fence error=%v code=%s; want code=%s", err, domain.CodeOf(err), want)
		}
		return nil
	})
}

func assertTaskRequirementRebaseCompletionBlocked(ctx context.Context, store *Store, current task.Task, want domain.ErrorCode) error {
	return store.WithTx(ctx, func(tx pgx.Tx) error {
		if current.CurrentRevision == nil {
			return fmt.Errorf("current Task revision is unavailable")
		}
		err := validateTaskRequirementRebaseForCompletion(ctx, tx, current.ID, current.OwnerID,
			*current.CurrentRevision, current.Authorization.Version)
		if want == "" && err == nil {
			return nil
		}
		if domain.CodeOf(err) != want {
			return fmt.Errorf("completion fence error=%v code=%s; want code=%s", err, domain.CodeOf(err), want)
		}
		return nil
	})
}
