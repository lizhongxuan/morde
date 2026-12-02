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

func TestPostgresTaskRequirementRebaseConfirmationFollowsTheBusinessDecision(t *testing.T) {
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

	// The earlier click stays fenced to its event, but changing only how the
	// same check runs does not ask the user to make the same decision twice.
	updated := current
	updated.Revision = 2
	updated.Steps = append([]task.PlanStep(nil), current.Steps...)
	updatedCheck := *current.Steps[0].VerificationCheck
	updatedCheck.Command = "go test -count=1 ./server"
	updated.Steps[0].VerificationCheck = &updatedCheck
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
	if !firstReview.Confirmed || secondReview.Confirmed || firstReview.ConfirmedAt == nil || !firstReview.ConfirmedAt.Equal(confirmedFirst.ConfirmedAt) {
		t.Fatalf("technical changes must retain only the original decision: first=%+v second=%+v", firstReview, secondReview)
	}
	secondCommand := taskRequirementRebaseConfirmationCommand(projected, secondReview, "rebase-item-confirm-new-second")
	if _, err := f.store.ConfirmTaskRequirementRebaseDisposition(ctx, secondCommand); err != nil {
		t.Fatalf("confirm second item on new event: %v", err)
	}
	if err := assertTaskRequirementRebaseDispatchBlocked(ctx, f.store, projected.Task, ""); err != nil {
		t.Fatalf("dispatch fence after current confirmations: %v", err)
	}
	if err := assertTaskRequirementRebaseCompletionBlocked(ctx, f.store, projected.Task, ""); err != nil {
		t.Fatalf("completion fence after current confirmations: %v", err)
	}
	changed := updated
	changed.Revision, changed.Scope = 3, "server package and published results"
	changedManifest := *updated.RequirementManifest
	changed.RequirementManifest = &changedManifest
	changed.RequirementManifest.Digest, err = changed.RequirementManifestDigest()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.CommitTaskProgress(ctx, postgresCloudDSHTaskPlanProgress(t, projected.Task, lease.Fence, changed,
		"rebase-business-scope-change", mustID(t, domain.NewStepID), 4)); err != nil {
		t.Fatal(err)
	}
	if err := assertTaskRequirementRebaseDispatchBlocked(ctx, f.store, projected.Task, domain.CodeConflict); err != nil {
		t.Fatalf("approval carried across a business scope change: %v", err)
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

func TestPostgresLegacyTaskCarriesSourceBoundRequirementsWithoutUserConfirmation(t *testing.T) {
	f := newAgentLifecycleFixture(t)
	ctx := context.Background()
	lease, _, err := f.service.Start(ctx, f.request)
	if err != nil {
		t.Fatal(err)
	}
	initial, err := f.store.GetTask(ctx, lease.Fence.TaskID, lease.Fence.OwnerID)
	if err != nil {
		t.Fatal(err)
	}
	var messageID, messageText string
	if err := f.store.pool.QueryRow(ctx, `SELECT id,content FROM conversation_messages
WHERE task_id=$1 AND owner_id=$2 AND role='user' AND delivery_status='applied' ORDER BY sequence LIMIT 1`,
		lease.Fence.TaskID, lease.Fence.OwnerID).Scan(&messageID, &messageText); err != nil {
		t.Fatal(err)
	}
	current := postgresRebasePlan(t, 1, 1, messageID, "Run the existing required tests.")
	obligation := &current.RequirementManifest.Obligations[0]
	messageDigest := sha256.Sum256([]byte(messageText))
	obligation.Source.ContentSHA256, obligation.Selectors = hex.EncodeToString(messageDigest[:]), nil
	id, err := obligation.CanonicalID()
	if err != nil {
		t.Fatal(err)
	}
	obligation.ID = task.PlanVerificationRequirementID(id)
	current.Steps[0].VerificationCheck.Selectors = nil
	current.Steps[0].VerificationCheck.RequirementIDs = []task.PlanVerificationRequirementID{obligation.ID}
	current.RequirementManifest.Digest, err = current.RequirementManifestDigest()
	if err != nil {
		t.Fatal(err)
	}
	legacy := current
	legacy.TaskRevision, legacy.RequirementManifest = 0, nil
	legacy.Steps = append([]task.PlanStep(nil), current.Steps...)
	legacyCheck, source := *current.Steps[0].VerificationCheck, obligation.Source
	legacyCheck.ScopeMode, legacyCheck.RequirementIDs, legacyCheck.RequirementSource = "", nil, &source
	legacy.Steps[0].VerificationCheck = &legacyCheck
	if _, err := f.store.CommitTaskProgress(ctx, postgresCloudDSHTaskPlanProgress(t, initial.Task, lease.Fence, legacy,
		"source-bound-old-plan", mustID(t, domain.NewStepID), 1)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.pool.Exec(ctx, `UPDATE tasks SET current_revision=1,desired_revision=1 WHERE id=$1`,
		lease.Fence.TaskID); err != nil {
		t.Fatal(err)
	}
	details, err := f.store.GetTask(ctx, lease.Fence.TaskID, lease.Fence.OwnerID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.CommitTaskProgress(ctx, postgresCloudDSHTaskPlanProgress(t, details.Task, lease.Fence, current,
		"source-bound-new-plan", mustID(t, domain.NewStepID), 2)); err != nil {
		t.Fatal(err)
	}
	details, err = f.store.GetTask(ctx, lease.Fence.TaskID, lease.Fence.OwnerID)
	if err != nil || !details.LegacyVerificationPlanPreserved || details.RequirementManifestConfirmation != nil {
		t.Fatalf("expected a current server proof without a user attestation, got preserved=%t err=%v", details.LegacyVerificationPlanPreserved, err)
	}
	if err := assertTaskRequirementRebaseDispatchBlocked(ctx, f.store, details.Task, ""); err != nil {
		t.Fatal(err)
	}
	if err := assertTaskRequirementRebaseCompletionBlocked(ctx, f.store, details.Task, ""); err != nil {
		t.Fatal(err)
	}
	// If the original record is unavailable or no longer matches, the same
	// plan shape alone may not open either gate.
	if _, err := f.store.pool.Exec(ctx, `UPDATE conversation_messages SET content='superseded fixture text' WHERE id=$1`, messageID); err != nil {
		t.Fatal(err)
	}
	if err := assertTaskRequirementRebaseDispatchBlocked(ctx, f.store, details.Task, domain.CodeConflict); err != nil {
		t.Fatal(err)
	}
	if err := assertTaskRequirementRebaseCompletionBlocked(ctx, f.store, details.Task, domain.CodeInvalidState); err != nil {
		t.Fatal(err)
	}
	checkpoint := sha256.Sum256([]byte("current legacy task checkpoint"))
	if _, err := f.store.pool.Exec(ctx, `UPDATE tasks SET checkpoint_through_seq=3,checkpoint_digest=$2 WHERE id=$1`,
		lease.Fence.TaskID, checkpoint[:]); err != nil {
		t.Fatal(err)
	}
	broker, err := app.NewCloudDSHToolBroker(f.store, &app.RuntimeToolExecutor{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	err = broker.Complete(ctx, details.Task, app.CloudDSHTaskCompletion{
		AgentInstanceID: lease.Fence.AgentInstanceID, AgentGeneration: lease.Fence.AgentGeneration,
		AgentSessionID: lease.Fence.AgentSessionID, AuthorizationVersion: lease.Fence.AuthorizationVersion,
		CheckpointThroughSequence: 3, CheckpointDigest: checkpoint[:], Result: "Unverified candidate that must not be published.",
	})
	if err != nil {
		t.Fatalf("pause unverifiable legacy completion: %v", err)
	}
	paused, err := f.store.GetTask(ctx, lease.Fence.TaskID, lease.Fence.OwnerID)
	if err != nil || paused.Task.Status != task.StatusWaitingUser ||
		paused.Task.WaitingReason != task.WaitingReasonLegacyRequirementsUnresolved || paused.Task.Result != "" ||
		paused.PendingRequest != nil || paused.RequirementManifestConfirmation != nil {
		t.Fatalf("unverifiable legacy task did not pause without a confirmation request: status=%s reason=%q err=%v",
			paused.Task.Status, paused.Task.WaitingReason, err)
	}
	assertTaskTerminalDeliverySource(t, ctx, f.store, paused.Task.ID, paused.Task.EventSequence, "task.waiting_user", "waiting_unknown")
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
		if err == nil && want != "" {
			return fmt.Errorf("dispatch passed, want error code %s", want)
		}
		if err != nil && domain.CodeOf(err) != want {
			return fmt.Errorf("dispatch fence code %s, want %s: %w", domain.CodeOf(err), want, err)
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
		if err == nil && want != "" {
			return fmt.Errorf("completion passed, want error code %s", want)
		}
		if err != nil && domain.CodeOf(err) != want {
			return fmt.Errorf("completion fence code %s, want %s: %w", domain.CodeOf(err), want, err)
		}
		return nil
	})
}
