package postgres

import (
	"bytes"
	"context"
	"fmt"
	"testing"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
)

func TestConversationRouteStopDuringAdjustmentDeliversOnceInOriginalChat(t *testing.T) {
	f := newRouteActionsTestFixture(t)
	ctx := context.Background()
	target := createConversationRouteActionTask(t, f, "stop-adjustment-1", "Compare the two weekly reports")
	sibling := createConversationRouteActionTask(t, f, "stop-adjustment-2", "Summarize a different report")
	claimConversationRouteActionTask(t, f, target, "adjustment-task")
	claimConversationRouteActionTask(t, f, sibling, "sibling-task")

	change := f.receive(t, "stop-adjustment-3", "Only compare the dates", app.ConversationRoutingInput{ReferenceTaskID: target})
	snapshot, err := f.store.LoadConversationRouteSnapshot(ctx, change)
	if err != nil {
		t.Fatal(err)
	}
	snapshot.Context.ModelID = "p1234567"
	if err := f.store.ApplyConversationRoute(ctx, change, snapshot, app.ConversationRouteDecision{
		Action: app.ConversationRouteUpdate, TaskID: target,
	}); err != nil {
		t.Fatal(err)
	}
	assertConversationRouteActionTaskState(t, f, target, task.StatusPausing, 0, 1)

	stop := f.receive(t, "stop-adjustment-4", "Actually, stop that comparison", app.ConversationRoutingInput{ReferenceTaskID: target})
	snapshot, err = f.store.LoadConversationRouteSnapshot(ctx, stop)
	if err != nil {
		t.Fatal(err)
	}
	snapshot.Context.ModelID = "p1234567"
	if err := f.store.ApplyConversationRoute(ctx, stop, snapshot, app.ConversationRouteDecision{
		Action: app.ConversationRouteStop, TaskID: target, ExpectedRevision: 1,
		ModelOutput: fmt.Sprintf(`{"action":"stop","task_id":%q}`, target),
	}); err != nil {
		t.Fatal(err)
	}
	assertConversationRouteActionTaskState(t, f, target, task.StatusCancelling, 0, 1)
	assertConversationRouteActionTaskState(t, f, sibling, task.StatusRunning, 0, 0)
	if _, err := f.store.pool.Exec(ctx, `UPDATE task_stop_requests SET safe_after=clock_timestamp()-interval '1 second'
WHERE task_id=$1 AND status='pending'`, target); err != nil {
		t.Fatal(err)
	}
	stopClaim, found, err := f.store.ClaimNextTaskStop(ctx, "adjustment-stop", time.Minute)
	if err != nil || !found || stopClaim.Task.ID != target {
		t.Fatalf("stop claim: found=%t err=%v", found, err)
	}
	if _, err := f.store.CompleteTaskStop(ctx, target, stopClaim.Request.ID,
		stopClaim.Request.LeaseOwner, stopClaim.Request.LeaseVersion); err != nil {
		t.Fatal(err)
	}
	assertConversationRouteActionTaskState(t, f, target, task.StatusCancelled, 0, 1)
	assertConversationRouteActionTaskState(t, f, sibling, task.StatusRunning, 0, 0)
	if applied, err := f.store.ApplyNextConversationTaskRevision(ctx); err != nil || applied {
		t.Fatalf("cancelled task applied its pending change: applied=%t err=%v", applied, err)
	}

	sources, err := f.store.ClaimTaskTerminalDeliverySources(ctx, "stop-delivery", time.Minute, 1)
	if err != nil || len(sources) != 1 || sources[0].TaskID != target ||
		sources[0].SourceKind != app.TaskTerminalDeliverySourceCancellation {
		t.Fatalf("confirmed cancellation not claimable: sources=%v err=%v", sources, err)
	}
	facts, found, err := f.store.ReadTaskTerminalDeliverySourceFacts(ctx, sources[0])
	if err != nil || !found || facts.TaskStatus != string(task.StatusCancelled) {
		t.Fatalf("cancellation facts not available: found=%t status=%s err=%v", found, facts.TaskStatus, err)
	}
	sealer, err := app.NewSealer(bytes.Repeat([]byte{0x2a}, 32))
	if err != nil {
		t.Fatal(err)
	}
	reply := "原来的周报对比已停止，没有执行后来补充的调整。"
	ciphertext, err := app.SealTaskTerminalDeliveryReply(sealer, sources[0], app.TaskTerminalDeliveryReply{
		Kind: app.TaskTerminalDeliveryReplySystemState, Text: reply,
	})
	if err != nil {
		t.Fatal(err)
	}
	ready, changed, err := f.store.PersistTaskTerminalDeliveryReplyReady(ctx, sources[0], ciphertext)
	if err != nil || !changed {
		t.Fatalf("make cancellation reply ready: changed=%t err=%v", changed, err)
	}
	published, messageID, err := f.store.PublishTaskTerminalDeliveryReply(ctx, ready, reply)
	if err != nil || !published || !domain.ValidMessageID(messageID) {
		t.Fatalf("publish cancellation: published=%t err=%v", published, err)
	}
	if replay, id, err := f.store.PublishTaskTerminalDeliveryReply(ctx, ready, reply); err != nil || replay || id != messageID {
		t.Fatalf("replay duplicated cancellation: published=%t match=%t err=%v", replay, id == messageID, err)
	}
	var count int
	if err := f.store.pool.QueryRow(ctx, `SELECT count(*) FROM conversation_messages
WHERE id=$1 AND task_id=$2 AND conversation_id=$3 AND role='assistant' AND content=$4`,
		messageID, target, f.conversation.ID, reply).Scan(&count); err != nil || count != 1 {
		t.Fatalf("cancellation reply missing from original chat: count=%d err=%v", count, err)
	}
}
