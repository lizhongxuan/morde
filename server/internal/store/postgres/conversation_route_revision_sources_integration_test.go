package postgres

import (
	"context"
	"crypto/sha256"
	"sync"
	"testing"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
)

func TestConversationTaskRevisionBindsImmutableSourceAndFailsClosedOnTampering(t *testing.T) {
	f := newRouteActionsTestFixture(t)
	ctx := context.Background()

	initial := f.receive(t, "revision-source-initial", "Handle the first request", app.ConversationRoutingInput{})
	snapshot, err := f.store.LoadConversationRouteSnapshot(ctx, initial)
	if err != nil {
		t.Fatal(err)
	}
	snapshot.Context.ModelID = "p1234567"
	if err := f.store.ApplyConversationRoute(ctx, initial, snapshot, app.ConversationRouteDecision{Action: app.ConversationRouteNew}); err != nil {
		t.Fatal(err)
	}
	claimed, found, err := f.store.ClaimNextTask(ctx, "revision-source-worker", time.Minute)
	if err != nil || !found {
		t.Fatalf("claim source Task: found=%t err=%v", found, err)
	}

	const sourceContent = "Keep the approved scope and add this exact constraint."
	update := f.receive(t, "revision-source-update", sourceContent, app.ConversationRoutingInput{ReferenceTaskID: claimed.ID})
	updateSnapshot, err := f.store.LoadConversationRouteSnapshot(ctx, update)
	if err != nil || len(updateSnapshot.Context.Candidates) != 1 || updateSnapshot.Context.Candidates[0].TaskID != claimed.ID {
		t.Fatalf("revision snapshot = %+v err=%v", updateSnapshot.Context.Candidates, err)
	}
	updateSnapshot.Context.ModelID = "p1234567"
	decision := app.ConversationRouteDecision{Action: app.ConversationRouteUpdate, TaskID: claimed.ID,
		ExpectedRevision: updateSnapshot.Context.Candidates[0].Revision}

	const callers = 2
	results := make(chan error, callers)
	var group sync.WaitGroup
	for index := 0; index < callers; index++ {
		group.Add(1)
		go func() {
			defer group.Done()
			results <- f.store.ApplyConversationRoute(ctx, update, updateSnapshot, decision)
		}()
	}
	group.Wait()
	close(results)
	succeeded, conflicts := 0, 0
	for err := range results {
		if err == nil {
			succeeded++
		} else if domain.CodeOf(err) == domain.CodeConflict {
			conflicts++
		} else {
			t.Fatalf("concurrent revision acceptance failed: %v", err)
		}
	}
	if succeeded != 1 || conflicts != 1 {
		t.Fatalf("concurrent replay produced success=%d conflicts=%d", succeeded, conflicts)
	}

	wantDigest := sha256.Sum256([]byte(sourceContent))
	var messageID, intentConversationID string
	var messageSequence int64
	var sourceDigest []byte
	if err := f.store.pool.QueryRow(ctx, `SELECT intent.message_id,intent.conversation_id,intent.message_sequence,intent.source_content_sha256
FROM task_revision_intents intent WHERE intent.task_id=$1 AND intent.expected_revision=0`, claimed.ID).
		Scan(&messageID, &intentConversationID, &messageSequence, &sourceDigest); err != nil {
		t.Fatal(err)
	}
	if messageID != update.Message.ID || intentConversationID != update.Message.ConversationID ||
		messageSequence != update.Message.Sequence || string(sourceDigest) != string(wantDigest[:]) {
		t.Fatalf("revision source binding = message:%s conversation:%s sequence:%d digest:%x",
			messageID, intentConversationID, messageSequence, sourceDigest)
	}

	otherConversation := createMainConversationForTest(t, f.store, f.ownerID)
	otherMessage := f.receiveInConversation(t, otherConversation.ID, "revision-source-other-session", "A different session message",
		app.ConversationRoutingInput{})
	if _, err := f.store.pool.Exec(ctx, `INSERT INTO task_revision_intents
(message_id,task_id,owner_id,initiator_id,conversation_id,message_sequence,expected_revision,state)
VALUES ($1,$2,$3,$4,$5,$6,0,'applied')`, otherMessage.Message.ID, claimed.ID, f.ownerID, f.ownerID,
		update.Message.ConversationID, otherMessage.Message.Sequence); err == nil {
		t.Fatal("accepted a revision source from another conversation")
	}
	if _, err := f.store.pool.Exec(ctx, `UPDATE task_revision_intents SET source_content_sha256=decode(repeat('00',32),'hex')
WHERE task_id=$1 AND expected_revision=0`, claimed.ID); err == nil {
		t.Fatal("allowed a persisted revision source digest to change")
	}

	if _, err := f.store.pool.Exec(ctx, `UPDATE conversation_messages SET content=content||' tampered' WHERE id=$1`, update.Message.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.pool.Exec(ctx, `UPDATE task_stop_requests SET safe_after=clock_timestamp()-interval '1 second'
WHERE task_id=$1 AND status='pending'`, claimed.ID); err != nil {
		t.Fatal(err)
	}
	stop, found, err := f.store.ClaimNextTaskStop(ctx, "revision-source-stop-worker", time.Minute)
	if err != nil || !found || stop.Task.ID != claimed.ID {
		t.Fatalf("claim revision stop: found=%t err=%v", found, err)
	}
	if _, err := f.store.CompleteTaskStop(ctx, claimed.ID, stop.Request.ID, stop.Request.LeaseOwner, stop.Request.LeaseVersion); err != nil {
		t.Fatal(err)
	}
	if applied, err := f.store.ApplyNextConversationTaskRevision(ctx); err != nil || applied {
		t.Fatalf("tampered revision source was applied: applied=%t err=%v", applied, err)
	}
	var status, routeState string
	var currentRevision, desiredRevision int64
	if err := f.store.pool.QueryRow(ctx, `SELECT task.status,task.current_revision,task.desired_revision,route.state
FROM tasks task JOIN conversation_message_routes route ON route.message_id=$2 WHERE task.id=$1`, claimed.ID, update.Message.ID).
		Scan(&status, &currentRevision, &desiredRevision, &routeState); err != nil {
		t.Fatal(err)
	}
	if status != string(task.StatusPaused) || currentRevision != 0 || desiredRevision != 1 || routeState != "waiting_adjustment" {
		t.Fatalf("tampered source changed Task state: status=%s current=%d desired=%d route=%s",
			status, currentRevision, desiredRevision, routeState)
	}
	var intentCount int
	if err := f.store.pool.QueryRow(ctx, `SELECT count(*) FROM task_revision_intents WHERE task_id=$1`, claimed.ID).Scan(&intentCount); err != nil || intentCount != 1 {
		t.Fatalf("revision replay changed source intent count: count=%d err=%v", intentCount, err)
	}
}
