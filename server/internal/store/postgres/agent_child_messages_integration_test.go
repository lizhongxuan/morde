package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"testing"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
)

func TestPostgresDirectedChildMessagesPersistAndFenceTargets(t *testing.T) {
	ctx := context.Background()
	fixture := createS03RunningAgentTask(t, newRouteActionsTestFixture(t), "directed-child-message-delivery", false)
	children, err := app.NewAgentChildSessionService(fixture.route.store)
	if err != nil {
		t.Fatal(err)
	}
	sealer, err := app.NewSealer(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	if err := children.SetMessageSealer(sealer); err != nil {
		t.Fatal(err)
	}
	root := fixture.fence.AgentSessionID
	baseline := rootAgentCheckpointBaselineForTest(t, fixture.route.store, fixture.task.ID, fixture.task.OwnerID, root)
	createChild := func(key string) app.AgentChildSession {
		t.Helper()
		child, replayed, err := children.Create(ctx, app.AgentChildSessionCommand{Fence: fixture.fence,
			ParentSessionID: root, SpawnKey: key, RootCheckpointThroughSequence: baseline,
			Arguments: []byte(`{"objective":"work independently"}`), Title: "Child", Summary: "Work", Background: true})
		if err != nil || replayed || child.Step.Status != task.StepRunning || !child.Background {
			t.Fatalf("create background child: child=%+v replayed=%t err=%v", child, replayed, err)
		}
		return child
	}
	first, sibling, stale := createChild("first_child"), createChild("sibling_child"), createChild("stale_child")
	revision := int64(0)
	if fixture.task.CurrentRevision != nil {
		revision = *fixture.task.CurrentRevision
	}
	createMessage := func(child app.AgentChildSession, callID, content string) app.AgentChildSessionMessage {
		t.Helper()
		message, replayed, err := children.CreateMessage(ctx, app.AgentChildSessionMessageCommand{Fence: fixture.fence,
			TaskRevision: revision, ConversationID: fixture.task.ConversationID, ParentSessionID: root,
			ChildSessionID: child.SessionID, CallID: callID, Content: content})
		if err != nil || replayed || message.Status != app.AgentChildSessionMessagePending {
			t.Fatalf("enqueue child message for %s: message=%+v replayed=%t err=%v", child.SessionID, message, replayed, err)
		}
		return message
	}
	firstMessage := createMessage(first, "correct_first", "Please recheck the calculation.")
	siblingMessage := createMessage(sibling, "correct_sibling", "Please verify the source.")
	staleMessage := createMessage(stale, "correct_stale", "This will become stale.")

	listed, err := children.ListMessages(ctx, fixture.fence, root)
	if err != nil || len(listed) != 3 || listed[0].ChildSessionID != first.SessionID || listed[1].ChildSessionID != sibling.SessionID || listed[2].ChildSessionID != stale.SessionID {
		t.Fatalf("list persisted pending child messages: listed=%+v err=%v", listed, err)
	}
	claimedFirst, replayed, err := children.ClaimMessage(ctx, fixture.fence, root, first.SessionID, firstMessage.OperationKey)
	if err != nil || replayed || claimedFirst.Status != app.AgentChildSessionMessageDelivering || claimedFirst.MessageID != firstMessage.MessageID {
		t.Fatalf("claim first child message: value=%+v replayed=%t err=%v", claimedFirst, replayed, err)
	}
	if _, _, err := children.ClaimMessage(ctx, fixture.fence, root, sibling.SessionID, firstMessage.OperationKey); domain.CodeOf(err) != domain.CodeUnauthenticated {
		t.Fatalf("message was claimable by sibling target: %v", err)
	}
	assertState := func(operationKey, want string) {
		t.Helper()
		var state string
		if err := fixture.route.store.pool.QueryRow(ctx, `SELECT state FROM task_agent_child_messages
WHERE task_id=$1 AND parent_session_id=$2 AND operation_key=$3`, fixture.task.ID, root, operationKey).Scan(&state); err != nil || state != want {
			t.Fatalf("message state for %s = %q err=%v; want %q", operationKey, state, err, want)
		}
	}
	assertState(siblingMessage.OperationKey, "pending")

	checkpoints, err := app.NewAgentCheckpointService(fixture.route.store, sealer)
	if err != nil {
		t.Fatal(err)
	}
	checkpointFence := app.AgentCheckpointFence{TaskID: fixture.fence.TaskID, OwnerID: fixture.fence.OwnerID,
		InitiatorID: fixture.fence.InitiatorID, AgentInstanceID: fixture.fence.AgentInstanceID,
		AgentGeneration: fixture.fence.AgentGeneration, AgentSessionID: first.SessionID, AgentRootSessionID: root,
		AuthorizationVersion: fixture.fence.AuthorizationVersion, LeaseOwner: fixture.fence.LeaseOwner,
		LeaseVersion: fixture.fence.LeaseVersion, EngineVersion: fixture.fence.EngineVersion, ProfileVersion: fixture.fence.ProfileVersion}
	eventData, err := json.Marshal(map[string]any{"id": firstMessage.MessageID, "role": "user",
		"content": []map[string]string{{"type": "text", "text": firstMessage.Content}},
		"source": map[string]string{"kind": "plugin", "plugin": "morde-child-message",
			"operation_key": firstMessage.OperationKey, "content_sha256": hex.EncodeToString(firstMessage.ContentSHA256)}})
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(map[string]any{"header": map[string]string{"id": first.SessionID}, "from_seq": 0,
		"events": []map[string]any{{"seq": 0, "type": "user/message", "data": json.RawMessage(eventData)}}})
	if err != nil {
		t.Fatal(err)
	}
	checkpointDigest := sha256.Sum256(payload)
	if _, err := checkpoints.Save(ctx, app.AgentCheckpointCommand{Fence: checkpointFence, From: 0, Through: 0,
		Digest: checkpointDigest[:], Payload: payload}); err != nil {
		t.Fatalf("persist first child inbox checkpoint: %v", err)
	}
	// Recreate the application service to model a Worker restart after the
	// checkpoint write but before the delivery acknowledgment was recorded.
	restartedChildren, err := app.NewAgentChildSessionService(fixture.route.store)
	if err != nil {
		t.Fatal(err)
	}
	if err := restartedChildren.SetMessageSealer(sealer); err != nil {
		t.Fatal(err)
	}
	recovered, replayed, err := restartedChildren.ClaimMessage(ctx, fixture.fence, root, first.SessionID, firstMessage.OperationKey)
	if err != nil || !replayed || recovered.Status != app.AgentChildSessionMessageDelivering {
		t.Fatalf("recover durable delivery after Worker restart: message=%+v replayed=%t err=%v", recovered, replayed, err)
	}
	applied, replayed, err := restartedChildren.SettleMessage(ctx, app.AgentChildSessionMessageSettlement{Fence: fixture.fence,
		ParentSessionID: root, ChildSessionID: first.SessionID, OperationKey: firstMessage.OperationKey,
		MessageID: firstMessage.MessageID, ContentSHA256: firstMessage.ContentSHA256,
		Status: app.AgentChildSessionMessageApplied, CheckpointSequence: 0, CheckpointThrough: 0, CheckpointDigest: checkpointDigest[:]})
	if err != nil || replayed || applied.Status != app.AgentChildSessionMessageApplied || applied.CheckpointDigest == nil {
		t.Fatalf("settle durable child checkpoint receipt: value=%+v replayed=%t err=%v", applied, replayed, err)
	}
	assertState(firstMessage.OperationKey, "applied")
	if _, replayed, err := restartedChildren.SettleMessage(ctx, app.AgentChildSessionMessageSettlement{Fence: fixture.fence,
		ParentSessionID: root, ChildSessionID: first.SessionID, OperationKey: firstMessage.OperationKey,
		MessageID: firstMessage.MessageID, ContentSHA256: firstMessage.ContentSHA256,
		Status: app.AgentChildSessionMessageApplied, CheckpointSequence: 0, CheckpointThrough: 0, CheckpointDigest: checkpointDigest[:]}); err != nil || !replayed {
		t.Fatalf("reconcile applied receipt after restart: replayed=%t err=%v", replayed, err)
	}

	claimedSibling, replayed, err := children.ClaimMessage(ctx, fixture.fence, root, sibling.SessionID, siblingMessage.OperationKey)
	if err != nil || replayed || claimedSibling.Status != app.AgentChildSessionMessageDelivering {
		t.Fatalf("claim sibling message independently: value=%+v replayed=%t err=%v", claimedSibling, replayed, err)
	}
	unknown, replayed, err := children.SettleMessage(ctx, app.AgentChildSessionMessageSettlement{Fence: fixture.fence,
		ParentSessionID: root, ChildSessionID: sibling.SessionID, OperationKey: siblingMessage.OperationKey,
		MessageID: siblingMessage.MessageID, ContentSHA256: siblingMessage.ContentSHA256,
		Status: app.AgentChildSessionMessageUnknown, CheckpointSequence: -1, CheckpointThrough: -1})
	if err != nil || replayed || unknown.Status != app.AgentChildSessionMessageUnknown {
		t.Fatalf("record result-unknown after restart: value=%+v replayed=%t err=%v", unknown, replayed, err)
	}
	if settled, replayed, err := children.SettleMessage(ctx, app.AgentChildSessionMessageSettlement{Fence: fixture.fence,
		ParentSessionID: root, ChildSessionID: sibling.SessionID, OperationKey: siblingMessage.OperationKey,
		MessageID: siblingMessage.MessageID, ContentSHA256: siblingMessage.ContentSHA256,
		Status: app.AgentChildSessionMessageApplied, CheckpointSequence: 0, CheckpointThrough: 0, CheckpointDigest: checkpointDigest[:]}); err != nil || !replayed || settled.Status != app.AgentChildSessionMessageUnknown {
		t.Fatalf("unknown receipt was incorrectly promoted to applied: value=%+v replayed=%t err=%v", settled, replayed, err)
	}
	assertState(siblingMessage.OperationKey, "unknown")

	if _, err := fixture.route.store.pool.Exec(ctx, `UPDATE tasks SET current_revision=current_revision+1,desired_revision=desired_revision+1 WHERE id=$1`, fixture.task.ID); err != nil {
		t.Fatal(err)
	}
	listed, err = children.ListMessages(ctx, fixture.fence, root)
	if err != nil || len(listed) != 0 {
		t.Fatalf("stale revision message leaked into inbox: listed=%+v err=%v", listed, err)
	}
	assertState(staleMessage.OperationKey, "unknown")
}
