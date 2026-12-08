package postgres

import (
	"context"
	"testing"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
)

func TestPostgresConversationResultConfirmationIsExplicitAndIdempotent(t *testing.T) {
	f := newAgentLifecycleFixture(t)
	ctx := context.Background()
	lease, _, err := f.service.Start(ctx, f.request)
	if err != nil {
		t.Fatal(err)
	}
	current, err := f.store.GetTask(ctx, lease.Fence.TaskID, lease.Fence.OwnerID)
	if err != nil || current.Task.CurrentRevision == nil {
		t.Fatalf("load running Task: task=%+v err=%v", current.Task, err)
	}
	resultStepID := mustID(t, domain.NewStepID)
	event, err := f.store.CommitTaskProgress(ctx, app.TaskProgress{
		TaskID: current.Task.ID, LeaseOwner: lease.Fence.LeaseOwner, LeaseVersion: lease.Fence.LeaseVersion,
		Status: task.StatusCompleted, CurrentStep: resultStepID, Result: "The requested work is complete.", Usage: current.Task.Usage,
		Steps:                []task.Step{{ID: resultStepID, TaskID: current.Task.ID, Sequence: 1, Kind: "result", Status: task.StepSucceeded}},
		PublishResultMessage: true,
		Event:                task.Event{TaskID: current.Task.ID, Type: "task.result", Payload: []byte("{\"status\":\"completed\"}")},
	})
	if err != nil || event.Type != "task.result" {
		t.Fatalf("commit final Task result: event=%+v err=%v", event, err)
	}
	var messageID string
	var revision int64
	if err := f.store.pool.QueryRow(ctx, "SELECT message_id,task_revision FROM task_outcome_publication_slots WHERE task_id=$1 AND publication_kind='final'", current.Task.ID).
		Scan(&messageID, &revision); err != nil {
		t.Fatalf("load final result publication anchor: %v", err)
	}

	read := app.ConversationResultReadReceipt{ConversationID: current.Task.ConversationID, TaskID: current.Task.ID,
		TaskRevision: &revision, MessageID: messageID}
	matched, recorded, err := f.store.RecordConversationResultReadReceipt(ctx, current.Task.InitiatorID, read)
	if err != nil || !matched || !recorded {
		t.Fatalf("record automatic read receipt: matched=%t recorded=%t err=%v", matched, recorded, err)
	}
	var confirmationCount int
	if err := f.store.pool.QueryRow(ctx, "SELECT count(*) FROM conversation_result_confirmations WHERE task_id=$1", current.Task.ID).
		Scan(&confirmationCount); err != nil || confirmationCount != 0 {
		t.Fatalf("automatic read created explicit confirmation: count=%d err=%v", confirmationCount, err)
	}

	confirmation := app.ConversationResultConfirmation{ConversationID: current.Task.ConversationID, TaskID: current.Task.ID,
		TaskRevision: &revision, MessageID: messageID}
	const parallelConfirmers = 8
	type result struct {
		matched, recorded bool
		err               error
	}
	results := make(chan result, parallelConfirmers)
	for range parallelConfirmers {
		go func() {
			matched, recorded, err := f.store.RecordConversationResultConfirmation(ctx, current.Task.InitiatorID, confirmation)
			results <- result{matched: matched, recorded: recorded, err: err}
		}()
	}
	recordedConfirmations := 0
	for range parallelConfirmers {
		value := <-results
		if value.err != nil || !value.matched {
			t.Fatalf("concurrent confirmation = matched %t recorded %t err=%v", value.matched, value.recorded, value.err)
		}
		if value.recorded {
			recordedConfirmations++
		}
	}
	if recordedConfirmations != 1 {
		t.Fatalf("concurrent confirmation inserted %d records, want exactly one", recordedConfirmations)
	}
	if err := f.store.pool.QueryRow(ctx, "SELECT count(*) FROM conversation_result_confirmations WHERE actor_id=$1 AND task_id=$2 AND task_revision=$3",
		current.Task.InitiatorID, current.Task.ID, revision).Scan(&confirmationCount); err != nil || confirmationCount != 1 {
		t.Fatalf("confirmation count=%d err=%v", confirmationCount, err)
	}
	details, err := f.store.GetTask(ctx, current.Task.ID, current.Task.InitiatorID)
	if err != nil || details.Outcome == nil || details.Outcome.ConfirmedAt == nil || details.Outcome.ConfirmedAt.IsZero() {
		t.Fatalf("Task snapshot omitted explicit confirmation: outcome=%+v err=%v", details.Outcome, err)
	}

	matched, recorded, err = f.store.RecordConversationResultConfirmation(ctx, current.Task.InitiatorID, confirmation)
	if err != nil || !matched || recorded {
		t.Fatalf("confirmation replay = matched %t recorded %t err=%v", matched, recorded, err)
	}
	wrongAnchor := confirmation
	wrongAnchor.MessageID = mustID(t, domain.NewMessageID)
	if _, _, err := f.store.RecordConversationResultConfirmation(ctx, current.Task.InitiatorID, wrongAnchor); domain.CodeOf(err) != domain.CodeIdempotencyConflict {
		t.Fatalf("different result anchor retry = %v, want idempotency conflict", err)
	}
	otherRevision := revision + 1
	wrongRevision := confirmation
	wrongRevision.TaskRevision = &otherRevision
	matched, recorded, err = f.store.RecordConversationResultConfirmation(ctx, current.Task.InitiatorID, wrongRevision)
	if err != nil || matched || recorded {
		t.Fatalf("unpublished revision confirmation = matched %t recorded %t err=%v", matched, recorded, err)
	}
	matched, recorded, err = f.store.RecordConversationResultConfirmation(ctx, "u0000000", confirmation)
	if err != nil || matched || recorded {
		t.Fatalf("non-initiator confirmation = matched %t recorded %t err=%v", matched, recorded, err)
	}
}
