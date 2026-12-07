package postgres

import (
	"context"
	"crypto/sha256"
	"fmt"
	"testing"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"
	"morde/server/internal/domain/task"
)

func TestPostgresConversationResultReadReceiptUsesFinalPublicationAnchor(t *testing.T) {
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

	progressStepID := mustID(t, domain.NewStepID)
	progressMessageID := mustID(t, domain.NewMessageID)
	if _, err := f.store.CommitTaskProgress(ctx, app.TaskProgress{
		TaskID: current.Task.ID, LeaseOwner: lease.Fence.LeaseOwner, LeaseVersion: lease.Fence.LeaseVersion,
		Status: task.StatusRunning, CurrentStep: progressStepID, Usage: current.Task.Usage,
		Steps: []task.Step{{ID: progressStepID, TaskID: current.Task.ID, Sequence: 1, Kind: "model", Status: task.StepRunning}},
		AssistantMessage: &conversation.Message{ID: progressMessageID, ConversationID: current.Task.ConversationID,
			OwnerID: current.Task.OwnerID, ActorID: current.Task.InitiatorID, TaskID: current.Task.ID,
			Role: conversation.RoleAssistant, Content: "Working on it."},
		Event: task.Event{TaskID: current.Task.ID, Type: "task.step", Payload: []byte(`{"status":"running"}`)},
	}); err != nil {
		t.Fatalf("commit intermediate assistant progress: %v", err)
	}
	var slotCount int
	if err := f.store.pool.QueryRow(ctx, `SELECT count(*) FROM task_outcome_publication_slots WHERE task_id=$1`, current.Task.ID).Scan(&slotCount); err != nil || slotCount != 0 {
		t.Fatalf("intermediate progress created outcome slot: count=%d err=%v", slotCount, err)
	}

	result := "The requested work is complete."
	resultStepID := mustID(t, domain.NewStepID)
	event, err := f.store.CommitTaskProgress(ctx, app.TaskProgress{
		TaskID: current.Task.ID, LeaseOwner: lease.Fence.LeaseOwner, LeaseVersion: lease.Fence.LeaseVersion,
		Status: task.StatusCompleted, CurrentStep: resultStepID, Result: result, Usage: current.Task.Usage,
		Steps:                []task.Step{{ID: resultStepID, TaskID: current.Task.ID, Sequence: 2, Kind: "result", Status: task.StepSucceeded}},
		PublishResultMessage: true,
		Event:                task.Event{TaskID: current.Task.ID, Type: "task.result", Payload: []byte(`{"status":"completed"}`)},
	})
	if err != nil || event.Type != "task.result" {
		t.Fatalf("commit final Task result: event=%+v err=%v", event, err)
	}
	var publicationKind, sourceType, sourceKey, messageID string
	var revision int64
	var digest, messageDigest []byte
	if err := f.store.pool.QueryRow(ctx, `SELECT publication_kind,source_type,source_key,message_id,task_revision,content_sha256
FROM task_outcome_publication_slots WHERE task_id=$1`, current.Task.ID).Scan(
		&publicationKind, &sourceType, &sourceKey, &messageID, &revision, &digest); err != nil {
		t.Fatalf("read final result publication slot: %v", err)
	}
	if publicationKind != "final" || sourceType != "task_result_event" || sourceKey != fmt.Sprint(event.Sequence) ||
		revision != *current.Task.CurrentRevision || messageID == "" {
		t.Fatalf("unexpected final publication anchor: kind=%q source=%q/%q message=%q revision=%d", publicationKind, sourceType, sourceKey, messageID, revision)
	}
	if err := f.store.pool.QueryRow(ctx, `SELECT sha256(convert_to(content,'UTF8')) FROM conversation_messages WHERE id=$1 AND output_status IS NULL`, messageID).
		Scan(&messageDigest); err != nil || !equalDigest(digest, messageDigest) {
		t.Fatalf("publication digest does not bind the stored result message: digest=%x message=%x err=%v", digest, messageDigest, err)
	}

	read := app.ConversationResultReadReceipt{ConversationID: current.Task.ConversationID, TaskID: current.Task.ID,
		TaskRevision: current.Task.CurrentRevision, MessageID: messageID}
	matched, recorded, err := f.store.RecordConversationResultReadReceipt(ctx, current.Task.InitiatorID, read)
	if err != nil || !matched || !recorded {
		t.Fatalf("record final result read: matched=%t recorded=%t err=%v", matched, recorded, err)
	}
	matched, recorded, err = f.store.RecordConversationResultReadReceipt(ctx, current.Task.InitiatorID, read)
	if err != nil || !matched || recorded {
		t.Fatalf("replay final result read: matched=%t recorded=%t err=%v", matched, recorded, err)
	}
	var receiptCount int
	if err := f.store.pool.QueryRow(ctx, `SELECT count(*) FROM conversation_result_read_receipts WHERE actor_id=$1 AND task_id=$2 AND task_revision=$3`,
		current.Task.InitiatorID, current.Task.ID, revision).Scan(&receiptCount); err != nil || receiptCount != 1 {
		t.Fatalf("idempotent receipt count=%d err=%v", receiptCount, err)
	}

	differentAnchor := read
	differentAnchor.MessageID = mustID(t, domain.NewMessageID)
	if _, _, err := f.store.RecordConversationResultReadReceipt(ctx, current.Task.InitiatorID, differentAnchor); domain.CodeOf(err) != domain.CodeIdempotencyConflict {
		t.Fatalf("different message anchor replay = %v, want idempotency conflict", err)
	}
	wrongRevision := read
	otherRevision := revision + 1
	wrongRevision.TaskRevision = &otherRevision
	matched, recorded, err = f.store.RecordConversationResultReadReceipt(ctx, current.Task.InitiatorID, wrongRevision)
	if err != nil || matched || recorded {
		t.Fatalf("unpublished revision receipt = matched %t recorded %t err %v", matched, recorded, err)
	}
	matched, recorded, err = f.store.RecordConversationResultReadReceipt(ctx, "u0000000", read)
	if err != nil || matched || recorded {
		t.Fatalf("non-initiator receipt = matched %t recorded %t err %v", matched, recorded, err)
	}

	wrongDigest := sha256.Sum256([]byte("forged"))
	if _, err := f.store.pool.Exec(ctx, `UPDATE conversation_result_read_receipts SET content_sha256=$2 WHERE actor_id=$1 AND task_id=$3`,
		current.Task.InitiatorID, wrongDigest[:], current.Task.ID); err == nil {
		t.Fatal("database accepted a receipt digest detached from the final publication slot")
	}
}

func TestPostgresConversationResultReadReceiptRechecksProjectMembership(t *testing.T) {
	f := newProjectAttachmentFixture(t)
	ctx := context.Background()
	if _, err := f.store.pool.Exec(ctx, `UPDATE owner_execution_controls SET state='enabled' WHERE owner_id=$1`, f.member.UserID); err != nil {
		t.Fatal(err)
	}
	submission := newTestTaskSubmission(t, f.owner.UserID, "", "project-result-read-task", "complete a project task")
	submission.Task.InitiatorID = f.member.UserID
	submission.Task.ProjectID = f.projectID
	submission.Task.ConversationID = f.conversationID
	submission.Task.Authorization.TokenID = testSessionTokenID(f.member.UserID)
	submission.Idempotency = testIdempotency(f.member.UserID, "project-result-read-task", "project-result-read-task")
	submission.Message.ConversationID = f.conversationID
	submission.Message.ActorID = f.member.UserID
	created, err := f.store.SubmitTask(ctx, submission)
	if err != nil {
		t.Fatalf("submit project Task: %v", err)
	}
	claimed, found, err := f.store.ClaimNextTask(ctx, "project-result-read-worker", time.Minute)
	if err != nil || !found || claimed.ID != created.Task.ID {
		t.Fatalf("claim project Task: claimed=%+v found=%t err=%v", claimed, found, err)
	}
	stepID := mustID(t, domain.NewStepID)
	event, err := f.store.CommitTaskProgress(ctx, app.TaskProgress{
		TaskID: claimed.ID, LeaseOwner: claimed.Lease.Owner, LeaseVersion: claimed.Lease.Version,
		Status: task.StatusCompleted, CurrentStep: stepID, Result: "Project task result.", Usage: claimed.Usage,
		Steps:                []task.Step{{ID: stepID, TaskID: claimed.ID, Sequence: 1, Kind: "result", Status: task.StepSucceeded}},
		PublishResultMessage: true,
		Event:                task.Event{TaskID: claimed.ID, Type: "task.result", Payload: []byte(`{"status":"completed"}`)},
	})
	if err != nil {
		t.Fatalf("complete project Task: event=%+v err=%v", event, err)
	}
	var messageID string
	var revision int64
	if err := f.store.pool.QueryRow(ctx, `SELECT message_id,task_revision FROM task_outcome_publication_slots WHERE task_id=$1 AND publication_kind='final'`,
		claimed.ID).Scan(&messageID, &revision); err != nil {
		t.Fatalf("load project final result anchor: %v", err)
	}
	receipt := app.ConversationResultReadReceipt{ConversationID: f.conversationID, TaskID: claimed.ID,
		TaskRevision: &revision, MessageID: messageID}
	matched, recorded, err := f.store.RecordConversationResultReadReceipt(ctx, f.member.UserID, receipt)
	if err != nil || !matched || !recorded {
		t.Fatalf("project member result read: matched=%t recorded=%t err=%v", matched, recorded, err)
	}
	matched, recorded, err = f.store.RecordConversationResultReadReceipt(ctx, f.owner.UserID, receipt)
	if err != nil || matched || recorded {
		t.Fatalf("project owner who did not initiate Task receipt: matched=%t recorded=%t err=%v", matched, recorded, err)
	}
	matched, recorded, err = f.store.RecordConversationResultReadReceipt(ctx, f.outsider.UserID, receipt)
	if err != nil || matched || recorded {
		t.Fatalf("project outsider receipt: matched=%t recorded=%t err=%v", matched, recorded, err)
	}
	if _, err := f.store.pool.Exec(ctx, `DELETE FROM project_members WHERE project_id=$1 AND user_id=$2`, f.projectID, f.member.UserID); err != nil {
		t.Fatal(err)
	}
	matched, recorded, err = f.store.RecordConversationResultReadReceipt(ctx, f.member.UserID, receipt)
	if err != nil || matched || recorded {
		t.Fatalf("receipt after membership revocation: matched=%t recorded=%t err=%v", matched, recorded, err)
	}
}
