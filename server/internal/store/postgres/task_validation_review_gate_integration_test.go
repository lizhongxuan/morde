package postgres

import (
	"context"
	"testing"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
)

func TestPostgresTaskValidationReviewGateDeferralDoesNotExhaustAttempts(t *testing.T) {
	f := newAgentLifecycleFixture(t)
	ctx := context.Background()
	lease, _, err := f.service.Start(ctx, f.request)
	if err != nil {
		t.Fatal(err)
	}
	current, err := f.store.GetTask(ctx, lease.Fence.TaskID, lease.Fence.OwnerID)
	if err != nil {
		t.Fatal(err)
	}
	stepID := mustID(t, domain.NewStepID)
	_, err = f.store.CommitTaskProgress(ctx, app.TaskProgress{TaskID: current.Task.ID,
		LeaseOwner: lease.Fence.LeaseOwner, LeaseVersion: lease.Fence.LeaseVersion,
		Status: task.StatusCompleted, CurrentStep: stepID, Result: "A reviewable completion.", Usage: current.Task.Usage,
		Steps: []task.Step{{ID: stepID, TaskID: current.Task.ID, Sequence: 1, Kind: "model", Status: task.StepSucceeded}},
		Event: task.Event{TaskID: current.Task.ID, Type: "task.result", Payload: []byte(`{"status":"completed"}`)}})
	if err != nil {
		t.Fatal(err)
	}
	var last app.TaskValidationReviewClaim
	for iteration := 0; iteration < 10; iteration++ {
		claims, err := f.store.ClaimTaskValidationReviews(ctx, "gate-review-worker", 30*time.Second, 1)
		if err != nil || len(claims) != 1 {
			t.Fatalf("claim iteration %d: claims=%+v err=%v", iteration, claims, err)
		}
		claim := claims[0]
		if iteration > 0 {
			if released, err := f.store.DeferTaskValidationReviewForGate(ctx, last, 0); err != nil || released {
				t.Fatalf("old claim changed a new claim: released=%v err=%v", released, err)
			}
		}
		if evidence, err := f.store.EvaluateTaskValidationReviewGate(ctx, claim, nil); err != nil || evidence != nil {
			t.Fatalf("ordinary Task without a fix plan: evidence=%+v err=%v", evidence, err)
		}
		if released, err := f.store.DeferTaskValidationReviewForGate(ctx, claim, 0); err != nil || !released {
			t.Fatalf("defer iteration %d: released=%v err=%v", iteration, released, err)
		}
		var state string
		var attempts int
		if err := f.store.pool.QueryRow(ctx, `SELECT state,attempts FROM task_validation_reviews WHERE task_id=$1`, claim.TaskID).Scan(&state, &attempts); err != nil {
			t.Fatal(err)
		}
		if state != "pending" || attempts != 0 {
			t.Fatalf("deferral consumed retry budget: state=%s attempts=%d", state, attempts)
		}
		last = claim
	}
	claims, err := f.store.ClaimTaskValidationReviews(ctx, "gate-review-worker", 30*time.Second, 1)
	if err != nil || len(claims) != 1 {
		t.Fatalf("claim after ten deferrals: claims=%+v err=%v", claims, err)
	}
	if released, err := f.store.RetryTaskValidationReview(ctx, claims[0], 0); err != nil || !released {
		t.Fatalf("ordinary review failure could not retry: released=%v err=%v", released, err)
	}
	claims, err = f.store.ClaimTaskValidationReviews(ctx, "gate-review-worker", 30*time.Second, 1)
	if err != nil || len(claims) != 1 {
		t.Fatalf("claim after ordinary failure: claims=%+v err=%v", claims, err)
	}
	if released, err := f.store.DeferTaskValidationReviewForGate(ctx, claims[0], time.Minute); err != nil || !released {
		t.Fatalf("defer after ordinary failure: released=%v err=%v", released, err)
	}
	var attempts int
	if err := f.store.pool.QueryRow(ctx, `SELECT attempts FROM task_validation_reviews WHERE task_id=$1`, claims[0].TaskID).Scan(&attempts); err != nil || attempts != 1 {
		t.Fatalf("deferral discarded prior failure: attempts=%d err=%v", attempts, err)
	}
	if claims, err := f.store.ClaimTaskValidationReviews(ctx, "gate-review-worker", 30*time.Second, 1); err != nil || len(claims) != 0 {
		t.Fatalf("deferred review ignored its delay: claims=%+v err=%v", claims, err)
	}
}
