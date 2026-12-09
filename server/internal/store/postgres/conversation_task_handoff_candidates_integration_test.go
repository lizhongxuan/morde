package postgres

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
)

func TestConversationTaskCandidateSnapshotIncludesLiveTasksAndDetectsChanges(t *testing.T) {
	f := newRouteActionsTestFixture(t)
	ctx := context.Background()
	claim := f.receiveMainAgent(t, "candidate-live-snapshot-001", "check current work", app.ConversationRoutingInput{})
	initial, err := f.store.CaptureConversationTaskCandidateSnapshot(ctx, claim)
	if err != nil || initial.SnapshotID == "" || initial.Incomplete || len(initial.Candidates) != 0 {
		t.Fatalf("initial snapshot = %+v, err=%v", initial, err)
	}
	repeated, err := f.store.CaptureConversationTaskCandidateSnapshot(ctx, claim)
	if err != nil || repeated.SnapshotID != initial.SnapshotID {
		t.Fatalf("same live set did not reuse snapshot: %+v, err=%v", repeated, err)
	}

	// This Task is created after the user message was accepted. It must be in
	// the live set even though the older route-context view excludes it.
	creator := resultAggregationFixture{store: f.store, ownerID: f.ownerID, conversation: f.conversation}
	created := creator.createTask(t, f.ownerID, "created after the message")
	if err := f.store.ValidateConversationTaskCandidateSnapshot(ctx, claim, initial.SnapshotID); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("new Task did not invalidate snapshot: %v", err)
	}
	current, err := f.store.CaptureConversationTaskCandidateSnapshot(ctx, claim)
	if err != nil || current.Incomplete || len(current.Candidates) != 1 || current.Candidates[0].TaskID != created.ID ||
		current.Candidates[0].Objective != "" {
		t.Fatalf("live snapshot = %+v, err=%v", current, err)
	}
	if err := f.store.ValidateConversationTaskCandidateSnapshot(ctx, claim, current.SnapshotID); err != nil {
		t.Fatalf("unchanged snapshot rejected: %v", err)
	}
	if _, err := f.store.pool.Exec(ctx, `UPDATE tasks SET desired_revision=desired_revision+1 WHERE id=$1`, created.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.store.ValidateConversationTaskCandidateSnapshot(ctx, claim, current.SnapshotID); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("changed Task revision did not invalidate snapshot: %v", err)
	}
	otherClaim := claim
	otherClaim.Message.ConversationID = "c1234567"
	if err := f.store.ValidateConversationTaskCandidateSnapshot(ctx, otherClaim, current.SnapshotID); err == nil {
		t.Fatal("snapshot was accepted under a different conversation")
	}
}

func TestConversationTaskCandidateSnapshotPagesDoNotSkipCheckpointEvidence(t *testing.T) {
	f := newRouteActionsTestFixture(t)
	ctx := context.Background()
	claim := f.receiveMainAgent(t, "candidate-overflow-001", "check current work", app.ConversationRoutingInput{})
	creator := resultAggregationFixture{store: f.store, ownerID: f.ownerID, conversation: f.conversation}
	for i := 0; i <= maxConversationTaskHandoffCandidates; i++ {
		creator.createTask(t, f.ownerID, "candidate")
	}
	result, err := f.store.CaptureConversationTaskCandidateSnapshot(ctx, claim)
	if err != nil || !result.Incomplete || result.SnapshotID == "" || len(result.Candidates) != maxConversationTaskHandoffCandidates ||
		result.NextAfterTaskID != result.Candidates[len(result.Candidates)-1].TaskID {
		t.Fatalf("overflow snapshot = %+v, err=%v", result, err)
	}
	if _, err := f.store.ReadConversationTaskCandidatePage(ctx, claim, result.SnapshotID,
		result.NextAfterTaskID, "missing-call", "untrusted-cursor"); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("page advanced without checkpointed previous result: %v", err)
	}
	if err := f.store.WithTx(ctx, func(tx pgx.Tx) error {
		if err := validateConversationTaskCandidateSnapshotInTx(ctx, tx, claim, result.SnapshotID); err != nil {
			return err
		}
		last, _, incomplete, count, err := loadLiveConversationTaskCandidatePageInTx(ctx, tx, claim, result.NextAfterTaskID, true)
		if err != nil {
			return err
		}
		if incomplete || count != maxConversationTaskHandoffCandidates+1 || len(last) != 1 || last[0].TaskID <= result.NextAfterTaskID {
			t.Fatalf("last page = %+v, incomplete=%t count=%d", last, incomplete, count)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.pool.Exec(ctx, `UPDATE tasks SET desired_revision=desired_revision+1 WHERE id=$1`, result.Candidates[0].TaskID); err != nil {
		t.Fatal(err)
	}
	if err := f.store.ValidateConversationTaskCandidateSnapshot(ctx, claim, result.SnapshotID); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("changed paged snapshot was accepted: %v", err)
	}
}
