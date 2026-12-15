package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"sync"
	"testing"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"
)

func TestPostgresTaskOutcomePublicationCrossTaskIsolation(t *testing.T) {
	first := newAgentLifecycleFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	store := first.store

	firstIdentity := crossTaskOutcomeIdentity(t, ctx, store, first.request.Fence.TaskID)
	secondOwner := createPreRetirementTestUser(t, store, 3, 10_000, 20_000)
	secondSubmission, err := store.SubmitTask(ctx, newTestTaskSubmission(t, secondOwner.ID, "",
		"outcome-cross-task-second", "Independent Task B for outcome isolation."))
	if err != nil {
		t.Fatalf("submit second isolated Task: %v", err)
	}
	secondClaimed, found, err := store.ClaimNextTask(ctx, "outcome-cross-task-worker", time.Minute)
	if err != nil || !found || secondClaimed.ID != secondSubmission.Task.ID {
		t.Fatalf("claim second isolated Task: found=%t task=%q err=%v", found, secondClaimed.ID, err)
	}
	second := agentLifecycleFixture{store: store, request: app.AgentInstanceStart{Fence: app.AgentInstanceFence{
		TaskID: secondClaimed.ID, OwnerID: secondClaimed.OwnerID, InitiatorID: secondClaimed.InitiatorID,
		LeaseOwner: secondClaimed.Lease.Owner, LeaseVersion: secondClaimed.Lease.Version,
	}}}
	secondIdentity := crossTaskOutcomeIdentity(t, ctx, store, secondClaimed.ID)
	if firstIdentity.ownerID == secondIdentity.ownerID || firstIdentity.conversationID == secondIdentity.conversationID ||
		firstIdentity.initiatorID == secondIdentity.initiatorID || firstIdentity.taskID == secondIdentity.taskID {
		t.Fatalf("test fixture did not create independent Task identities: first=%+v second=%+v", firstIdentity, secondIdentity)
	}

	commitTaskTerminalDeliveryFailure(t, first)
	commitTaskTerminalDeliveryFailure(t, second)
	claims, err := store.ClaimTaskTerminalDeliverySources(ctx, "outcome-cross-task-publisher", 30*time.Second, 2)
	if err != nil || len(claims) != 2 {
		t.Fatalf("claim both Task-bound terminal sources: count=%d err=%v", len(claims), err)
	}
	claimsByTask := make(map[string]app.TaskTerminalDeliveryClaim, len(claims))
	for _, claim := range claims {
		claimsByTask[claim.TaskID] = claim
	}
	if claimsByTask[firstIdentity.taskID].DeliveryID == 0 || claimsByTask[secondIdentity.taskID].DeliveryID == 0 {
		t.Fatalf("claimed terminal sources are not separated by Task: tasks=%v", crossTaskOutcomeMapKeys(claimsByTask))
	}

	sealer, err := app.NewSealer(bytes.Repeat([]byte{0x63}, 32))
	if err != nil {
		t.Fatal(err)
	}
	byTask := map[string]*crossTaskOutcomePublished{
		firstIdentity.taskID: {
			ownerID: firstIdentity.ownerID, conversationID: firstIdentity.conversationID,
			initiatorID: firstIdentity.initiatorID, taskID: firstIdentity.taskID,
			taskRevision: firstIdentity.taskRevision, reply: "Task A completed its isolated status check.",
		},
		secondIdentity.taskID: {
			ownerID: secondIdentity.ownerID, conversationID: secondIdentity.conversationID,
			initiatorID: secondIdentity.initiatorID, taskID: secondIdentity.taskID,
			taskRevision: secondIdentity.taskRevision, reply: "Task B completed its isolated status check.",
		},
	}
	for _, claim := range claims {
		value := byTask[claim.TaskID]
		if value == nil || claim.OwnerID != value.ownerID || claim.ConversationID != value.conversationID ||
			claim.InitiatorID != value.initiatorID || claim.TaskRevision != value.taskRevision {
			t.Fatalf("terminal source crossed Task identity: claim=%+v expected=%+v", claim, value)
		}
		value.deliveryID, value.sourceKind, value.sourceSequence, value.sourceEvent =
			claim.DeliveryID, claim.SourceKind, claim.SourceEventSequence, claim.SourceEventType
		ciphertext, err := app.SealTaskTerminalDeliveryReply(sealer, claim, app.TaskTerminalDeliveryReply{
			Kind: app.TaskTerminalDeliveryReplySystemState, Text: value.reply,
		})
		if err != nil {
			t.Fatalf("seal Task %s reply: %v", claim.TaskID, err)
		}
		ready, changed, err := store.PersistTaskTerminalDeliveryReplyReady(ctx, claim, ciphertext)
		if err != nil || !changed || ready.State != app.TaskTerminalDeliveryStateReplyReady {
			t.Fatalf("persist Task %s reply-ready source: changed=%t state=%q err=%v", claim.TaskID, changed, ready.State, err)
		}
		value.ready = ready
	}

	type publication struct {
		taskID    string
		published bool
		messageID string
		err       error
	}
	start := make(chan struct{})
	results := make(chan publication, 2)
	var workers sync.WaitGroup
	for _, taskID := range []string{firstIdentity.taskID, secondIdentity.taskID} {
		value := byTask[taskID]
		workers.Add(1)
		go func() {
			defer workers.Done()
			<-start
			published, messageID, err := store.PublishTaskTerminalDeliveryReply(ctx, value.ready, value.reply)
			results <- publication{taskID: value.taskID, published: published, messageID: messageID, err: err}
		}()
	}
	close(start)
	workers.Wait()
	close(results)
	for result := range results {
		if result.err != nil || !result.published || !domain.ValidMessageID(result.messageID) {
			t.Fatalf("concurrent publication for Task %s: published=%t message=%q err=%v",
				result.taskID, result.published, result.messageID, result.err)
		}
		byTask[result.taskID].messageID = result.messageID
	}
	for _, taskID := range []string{firstIdentity.taskID, secondIdentity.taskID} {
		value := byTask[taskID]
		published, messageID, err := store.PublishTaskTerminalDeliveryReply(ctx, value.ready, value.reply)
		if err != nil || published || messageID != value.messageID {
			t.Fatalf("replay Task %s publication: published=%t message=%q want=%q err=%v",
				taskID, published, messageID, value.messageID, err)
		}
		assertCrossTaskOutcomeIdentity(t, ctx, store, value)
		assertCrossTaskOutcomeProjection(t, ctx, store, value)
	}

	// A terminal source claim is immutable. Re-label source A as Task B (or
	// source B as Task A) while leaving PublishedMessageID empty, as required
	// for a reply-ready claim. The request remains structurally valid, then the
	// stored source identity fence must refuse to publish it for the other Task.
	for _, pair := range []struct {
		sourceTask string
		targetTask string
	}{
		{sourceTask: firstIdentity.taskID, targetTask: secondIdentity.taskID},
		{sourceTask: secondIdentity.taskID, targetTask: firstIdentity.taskID},
	} {
		source, target := byTask[pair.sourceTask], byTask[pair.targetTask]
		crossed := source.ready
		crossed.TaskID, crossed.OwnerID, crossed.ConversationID = target.taskID, target.ownerID, target.conversationID
		crossed.InitiatorID, crossed.TaskRevision = target.initiatorID, target.taskRevision
		if crossed.PublishedMessageID != "" || !app.ValidTaskTerminalDeliveryClaim(crossed) {
			t.Fatalf("crossed source %s to Task %s is not a valid reply-ready claim: published message=%q",
				pair.sourceTask, pair.targetTask, crossed.PublishedMessageID)
		}
		published, messageID, err := store.PublishTaskTerminalDeliveryReply(ctx, crossed, target.reply)
		if err != nil || published || messageID != "" {
			t.Fatalf("crossed source %s to Task %s: published=%t message=%q err=%v",
				pair.sourceTask, pair.targetTask, published, messageID, err)
		}
	}

	// Parameter validation rejects a message ID on a reply-ready claim before
	// storage is consulted. Separately, content from the other Task is rejected
	// by the persisted source's response digest.
	for _, pair := range []struct {
		sourceTask string
		otherTask  string
	}{
		{sourceTask: firstIdentity.taskID, otherTask: secondIdentity.taskID},
		{sourceTask: secondIdentity.taskID, otherTask: firstIdentity.taskID},
	} {
		source, other := byTask[pair.sourceTask], byTask[pair.otherTask]
		crossedMessage := source.ready
		crossedMessage.PublishedMessageID = other.messageID
		if app.ValidTaskTerminalDeliveryClaim(crossedMessage) {
			t.Fatalf("reply-ready claim with foreign published message ID unexpectedly passed parameter validation")
		}
		published, messageID, err := store.PublishTaskTerminalDeliveryReply(ctx, crossedMessage, source.reply)
		if domain.CodeOf(err) != domain.CodeInvalidArgument || published || messageID != "" {
			t.Fatalf("crossed replay message for Task %s: published=%t message=%q want source message=%q err=%v",
				pair.sourceTask, published, messageID, source.messageID, err)
		}
		_, _, err = store.PublishTaskTerminalDeliveryReply(ctx, source.ready, other.reply)
		if domain.CodeOf(err) != domain.CodeIdempotencyConflict {
			t.Fatalf("crossed reply content for Task %s was not rejected: err=%v", pair.sourceTask, err)
		}
	}

	for _, taskID := range []string{firstIdentity.taskID, secondIdentity.taskID} {
		value := byTask[taskID]
		assertCrossTaskOutcomeIdentity(t, ctx, store, value)
		assertCrossTaskOutcomeProjection(t, ctx, store, value)
	}
	var slotCount, assistantCount, outputCount int
	if err := store.pool.QueryRow(ctx, `SELECT count(*) FROM task_outcome_publication_slots WHERE task_id=ANY($1::text[])`,
		[]string{firstIdentity.taskID, secondIdentity.taskID}).Scan(&slotCount); err != nil {
		t.Fatal(err)
	}
	if err := store.pool.QueryRow(ctx, `SELECT count(*) FROM conversation_messages
WHERE task_id=ANY($1::text[]) AND role='assistant' AND delivery_status='applied'`,
		[]string{firstIdentity.taskID, secondIdentity.taskID}).Scan(&assistantCount); err != nil {
		t.Fatal(err)
	}
	if err := store.pool.QueryRow(ctx, `SELECT count(*) FROM task_assistant_output_records
WHERE task_id=ANY($1::text[]) AND output_kind='assistant_message'`,
		[]string{firstIdentity.taskID, secondIdentity.taskID}).Scan(&outputCount); err != nil {
		t.Fatal(err)
	}
	if slotCount != 2 || assistantCount != 2 || outputCount != 2 {
		t.Fatalf("cross-task attempts changed formal publication cardinality: slots=%d messages=%d outputs=%d; want 2/2/2",
			slotCount, assistantCount, outputCount)
	}

	if _, err := store.GetTask(ctx, firstIdentity.taskID, secondIdentity.ownerID); domain.CodeOf(err) != domain.CodeNotFound {
		t.Fatalf("Task A outcome became readable by Task B owner: err=%v", err)
	}
	if _, err := store.GetTask(ctx, secondIdentity.taskID, firstIdentity.ownerID); domain.CodeOf(err) != domain.CodeNotFound {
		t.Fatalf("Task B outcome became readable by Task A owner: err=%v", err)
	}
	if _, err := store.ListMessages(ctx, firstIdentity.ownerID, secondIdentity.conversationID, app.PageRequest{Limit: 20}); domain.CodeOf(err) != domain.CodeNotFound {
		t.Fatalf("Task A owner read Task B conversation outcome: err=%v", err)
	}
	if _, err := store.ListMessages(ctx, secondIdentity.ownerID, firstIdentity.conversationID, app.PageRequest{Limit: 20}); domain.CodeOf(err) != domain.CodeNotFound {
		t.Fatalf("Task B owner read Task A conversation outcome: err=%v", err)
	}
}

type crossTaskOutcomeTestIdentity struct {
	ownerID        string
	conversationID string
	initiatorID    string
	taskID         string
	taskRevision   int64
}

func crossTaskOutcomeIdentity(t *testing.T, ctx context.Context, store *Store, taskID string) crossTaskOutcomeTestIdentity {
	t.Helper()
	var value crossTaskOutcomeTestIdentity
	value.taskID = taskID
	if err := store.pool.QueryRow(ctx, `SELECT owner_id,conversation_id,initiator_id,current_revision FROM tasks WHERE id=$1`, taskID).
		Scan(&value.ownerID, &value.conversationID, &value.initiatorID, &value.taskRevision); err != nil {
		t.Fatalf("read Task %s outcome fence: %v", taskID, err)
	}
	return value
}

type crossTaskOutcomePublished struct {
	ownerID        string
	conversationID string
	initiatorID    string
	taskID         string
	taskRevision   int64
	deliveryID     int64
	sourceKind     string
	sourceSequence int64
	sourceEvent    string
	reply          string
	ready          app.TaskTerminalDeliveryClaim
	messageID      string
}

func assertCrossTaskOutcomeIdentity(t *testing.T, ctx context.Context, store *Store, want *crossTaskOutcomePublished) {
	t.Helper()
	var publicationKind, sourceType, sourceKey, messageID string
	var slotOwner, slotConversation, slotInitiator, messageOwner, messageConversation, messageInitiator string
	var messageTaskID, taskOwner, taskConversation, taskInitiator, deliveryTaskID, deliveryOwner, deliveryConversation, deliveryInitiator string
	var deliverySourceKind, deliverySourceEvent, messageRole, messageSourceKind, messageDeliveryStatus, deliveryState string
	var outputKind, outputObjectID, outputState string
	var slotRevision, outputRevision, deliveryRevision, deliverySourceSequence int64
	var slotDigest, outputDigest, projectionDigest []byte
	err := store.pool.QueryRow(ctx, `SELECT slot.publication_kind,slot.source_type,slot.source_key,slot.message_id,
slot.owner_id,slot.conversation_id,slot.initiator_id,slot.task_revision,
task.owner_id,task.conversation_id,task.initiator_id,
delivery.task_id,delivery.owner_id,delivery.conversation_id,delivery.initiator_id,delivery.task_revision,delivery.source_kind,
delivery.source_event_sequence,delivery.source_event_type,delivery.state,
message.task_id,message.owner_id,message.conversation_id,message.actor_id,message.role,message.source_kind,message.delivery_status,
output.output_kind,output.object_id,output.task_revision,output.state,
slot.content_sha256,output.output_sha256,output.projection_sha256
FROM task_outcome_publication_slots slot
JOIN tasks task ON task.id=slot.task_id
JOIN task_terminal_delivery_outbox delivery ON delivery.id::text=slot.source_key AND delivery.task_id=slot.task_id
 AND delivery.owner_id=slot.owner_id AND delivery.conversation_id=slot.conversation_id
 AND delivery.initiator_id=slot.initiator_id AND delivery.source_kind=slot.source_type
JOIN conversation_messages message ON message.id=slot.message_id AND message.task_id=slot.task_id
 AND message.owner_id=slot.owner_id AND message.conversation_id=slot.conversation_id
 AND message.actor_id=slot.initiator_id AND message.role='assistant' AND message.source_kind='task'
 AND message.delivery_status='applied'
JOIN task_assistant_output_records output ON output.task_id=slot.task_id AND output.owner_id=slot.owner_id
 AND output.conversation_id=slot.conversation_id AND output.output_kind='assistant_message'
 AND output.object_id=slot.message_id AND output.task_revision=slot.task_revision AND output.state='sealed_v2'
WHERE slot.task_id=$1 AND slot.owner_id=$2 AND slot.task_revision=$3`, want.taskID, want.ownerID, want.taskRevision).
		Scan(&publicationKind, &sourceType, &sourceKey, &messageID, &slotOwner, &slotConversation, &slotInitiator, &slotRevision,
			&taskOwner, &taskConversation, &taskInitiator,
			&deliveryTaskID, &deliveryOwner, &deliveryConversation, &deliveryInitiator, &deliveryRevision, &deliverySourceKind,
			&deliverySourceSequence, &deliverySourceEvent, &deliveryState,
			&messageTaskID, &messageOwner, &messageConversation, &messageInitiator, &messageRole, &messageSourceKind, &messageDeliveryStatus,
			&outputKind, &outputObjectID, &outputRevision, &outputState,
			&slotDigest, &outputDigest, &projectionDigest)
	if err != nil {
		t.Fatalf("resolve Task %s published outcome through its source and sealed message: %v", want.taskID, err)
	}
	if publicationKind != string(taskOutcomePublicationStage) || sourceType != want.sourceKind || sourceKey != fmt.Sprint(want.deliveryID) ||
		messageID != want.messageID || slotOwner != want.ownerID || slotConversation != want.conversationID || slotInitiator != want.initiatorID ||
		slotRevision != want.taskRevision || taskOwner != want.ownerID || taskConversation != want.conversationID || taskInitiator != want.initiatorID ||
		deliveryTaskID != want.taskID || deliveryOwner != want.ownerID || deliveryConversation != want.conversationID ||
		deliveryInitiator != want.initiatorID || deliveryRevision != want.taskRevision || deliverySourceKind != want.sourceKind ||
		deliverySourceSequence != want.sourceSequence || deliverySourceEvent != want.sourceEvent ||
		deliveryState != string(app.TaskTerminalDeliveryStatePublished) || messageTaskID != want.taskID || messageOwner != want.ownerID ||
		messageConversation != want.conversationID || messageInitiator != want.initiatorID || messageRole != string(conversation.RoleAssistant) ||
		messageSourceKind != "task" || messageDeliveryStatus != string(conversation.DeliveryApplied) || outputKind != taskAssistantOutputKindMessage ||
		outputObjectID != want.messageID || outputRevision != want.taskRevision || outputState != taskAssistantOutputStateSealed {
		t.Fatalf("published outcome identity mismatch for Task %s: slot=%s/%s/%s/%s owner=%s conversation=%s initiator=%s revision=%d; task=%s/%s/%s; source=%s/%s/%s/%s/%s revision=%d event=%d/%s state=%s; message=%s/%s/%s/%s/%s/%s/%s; output=%s/%s/%d/%s",
			want.taskID, publicationKind, sourceType, sourceKey, messageID, slotOwner, slotConversation, slotInitiator, slotRevision,
			taskOwner, taskConversation, taskInitiator,
			deliveryTaskID, deliveryOwner, deliveryConversation, deliveryInitiator, deliverySourceKind, deliveryRevision,
			deliverySourceSequence, deliverySourceEvent, deliveryState,
			messageTaskID, messageOwner, messageConversation, messageInitiator, messageRole, messageSourceKind, messageDeliveryStatus,
			outputKind, outputObjectID, outputRevision, outputState)
	}
	wantDigest := sha256.Sum256([]byte(want.reply))
	if !bytes.Equal(slotDigest, wantDigest[:]) || !bytes.Equal(outputDigest, wantDigest[:]) {
		t.Fatalf("Task %s outcome/source digest does not match its reply", want.taskID)
	}
	var messageContent string
	if err := store.pool.QueryRow(ctx, `SELECT content FROM conversation_messages WHERE id=$1 AND task_id=$2`,
		want.messageID, want.taskID).Scan(&messageContent); err != nil {
		t.Fatal(err)
	}
	projection := sha256.Sum256([]byte(messageContent))
	if !bytes.Equal(projectionDigest, projection[:]) {
		t.Fatalf("Task %s outcome projection digest does not match its conversation message", want.taskID)
	}
}

func assertCrossTaskOutcomeProjection(t *testing.T, ctx context.Context, store *Store, want *crossTaskOutcomePublished) {
	t.Helper()
	details, err := store.GetTask(ctx, want.taskID, want.ownerID)
	if err != nil || details.Task.OwnerID != want.ownerID || details.Task.ConversationID != want.conversationID ||
		details.Task.InitiatorID != want.initiatorID || details.Outcome == nil || details.Outcome.TaskRevision != want.taskRevision ||
		details.Outcome.MessageID != want.messageID || details.Outcome.Kind != app.TaskOutcomeKindStage {
		t.Fatalf("Task %s current outcome projection crossed identity: details=%+v err=%v", want.taskID, details.Outcome, err)
	}
	page, err := store.ListMessages(ctx, want.ownerID, want.conversationID, app.PageRequest{Limit: 20})
	if err != nil {
		t.Fatalf("list Task %s conversation messages: %v", want.taskID, err)
	}
	var resultMessages int
	for _, message := range page.Items {
		if message.Role != conversation.RoleAssistant {
			continue
		}
		if message.TaskID != want.taskID || message.ID != want.messageID || message.ConversationID != want.conversationID || message.OwnerID != want.ownerID {
			t.Fatalf("Task %s conversation contains another Task's assistant result: %+v", want.taskID, message)
		}
		resultMessages++
	}
	if resultMessages != 1 {
		t.Fatalf("Task %s conversation published assistant result count=%d, want exactly 1", want.taskID, resultMessages)
	}
}

func crossTaskOutcomeMapKeys[V any](values map[string]V) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	return keys
}

func TestPostgresTaskOutcomeMessageProjectsRelatedTaskAndRejectsAmbiguity(t *testing.T) {
	fixture := newAgentLifecycleFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	identity := crossTaskOutcomeIdentity(t, ctx, fixture.store, fixture.request.Fence.TaskID)
	messageID, content := publishOutcomeForRelatedTaskProjection(t, fixture)
	if _, err := fixture.store.pool.Exec(ctx, `UPDATE conversation_messages SET task_id=NULL WHERE id=$1`, messageID); err != nil {
		t.Fatalf("remove direct Task ID from synthetic formal outcome message: %v", err)
	}
	page, err := fixture.store.ListMessages(ctx, identity.ownerID, identity.conversationID, app.PageRequest{Limit: 20})
	if err != nil {
		t.Fatalf("re-read personal conversation with Task outcome message: %v", err)
	}
	assertOutcomeRelatedTask(t, page.Items, messageID, "", identity.taskID)

	unpublishedMessageID := mustID(t, domain.NewMessageID)
	tx, err := fixture.store.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin unbound assistant message transaction: %v", err)
	}
	if err := insertMessage(ctx, tx, conversation.Message{ID: unpublishedMessageID, OwnerID: identity.ownerID,
		ActorID: identity.initiatorID, ConversationID: identity.conversationID, Role: conversation.RoleAssistant,
		Content: "Synthetic assistant message without a published Task outcome.", SourceKind: "conversation",
		DeliveryStatus: conversation.DeliveryApplied}); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("insert assistant message without an outcome slot: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit unbound assistant message: %v", err)
	}
	page, err = fixture.store.ListMessages(ctx, identity.ownerID, identity.conversationID, app.PageRequest{Limit: 20})
	if err != nil {
		t.Fatalf("re-read personal conversation with unpublished assistant message: %v", err)
	}
	assertOutcomeRelatedTask(t, page.Items, unpublishedMessageID, "", "")

	secondSubmission := newTestTaskSubmission(t, identity.ownerID, "", "outcome-related-task-ambiguity", "Ambiguous outcome source Task.")
	secondSubmission.Task.ConversationID = identity.conversationID
	secondSubmission.Task.InitiatorID = identity.initiatorID
	secondSubmission.Message.ConversationID = identity.conversationID
	secondSubmission.Message.ActorID = identity.initiatorID
	secondSubmission.Idempotency = testIdempotency(identity.ownerID, "task.submit", "outcome-related-task-ambiguity")
	secondTask, err := fixture.store.SubmitTask(ctx, secondSubmission)
	if err != nil {
		t.Fatalf("submit second Task in the same conversation: %v", err)
	}
	secondIdentity := crossTaskOutcomeIdentity(t, ctx, fixture.store, secondTask.Task.ID)
	if secondIdentity.ownerID != identity.ownerID || secondIdentity.conversationID != identity.conversationID ||
		secondIdentity.initiatorID != identity.initiatorID || secondIdentity.taskRevision != identity.taskRevision {
		t.Fatalf("ambiguity fixture does not share the outcome identity scope: first=%+v second=%+v", identity, secondIdentity)
	}
	tx, err = fixture.store.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin second Task outcome slot transaction: %v", err)
	}
	if _, err := claimTaskOutcomePublicationSlotInTx(ctx, tx, secondIdentity.ownerID, secondIdentity.taskID,
		secondIdentity.taskRevision, taskOutcomePublicationStage, "conversation_result_review", messageID, messageID, content); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("add second Task claim for the same formal outcome message: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit ambiguous Task outcome fixture: %v", err)
	}
	page, err = fixture.store.ListMessages(ctx, identity.ownerID, identity.conversationID, app.PageRequest{Limit: 20})
	if err != nil {
		t.Fatalf("re-read personal conversation with ambiguous outcome slots: %v", err)
	}
	assertOutcomeRelatedTask(t, page.Items, messageID, "", "")
	if _, err := fixture.store.pool.Exec(ctx, `UPDATE tasks SET current_revision=current_revision+1,
desired_revision=desired_revision+1 WHERE id=$1 OR id=$2`, identity.taskID, secondIdentity.taskID); err != nil {
		t.Fatalf("advance Tasks beyond the published outcome revision: %v", err)
	}
	page, err = fixture.store.ListMessages(ctx, identity.ownerID, identity.conversationID, app.PageRequest{Limit: 20})
	if err != nil {
		t.Fatalf("re-read personal conversation with stale outcome slots: %v", err)
	}
	assertOutcomeRelatedTask(t, page.Items, messageID, "", "")
}

func TestPostgresTaskOutcomeRelatedTaskAppearsOnlyOnItsMessagePage(t *testing.T) {
	fixture := newAgentLifecycleFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	identity := crossTaskOutcomeIdentity(t, ctx, fixture.store, fixture.request.Fence.TaskID)
	messageID, _ := publishOutcomeForRelatedTaskProjection(t, fixture)
	if _, err := fixture.store.pool.Exec(ctx, `UPDATE conversation_messages SET task_id=NULL WHERE id=$1`, messageID); err != nil {
		t.Fatalf("remove direct Task ID from synthetic formal outcome message: %v", err)
	}

	followUpID := mustID(t, domain.NewMessageID)
	tx, err := fixture.store.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin later conversation message transaction: %v", err)
	}
	if err := insertMessage(ctx, tx, conversation.Message{ID: followUpID, OwnerID: identity.ownerID,
		ActorID: identity.initiatorID, ConversationID: identity.conversationID, Role: conversation.RoleUser,
		Content: "Synthetic follow-up after the published Task result.", SourceKind: "conversation"}); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("insert later conversation message: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit later conversation message: %v", err)
	}

	firstPage, err := fixture.store.ListMessages(ctx, identity.ownerID, identity.conversationID, app.PageRequest{Limit: 1})
	if err != nil || len(firstPage.Items) != 1 || firstPage.Items[0].ID != followUpID || firstPage.NextCursor == "" {
		t.Fatalf("first page should contain only the later follow-up: page=%+v err=%v", firstPage, err)
	}
	for _, message := range firstPage.Items {
		if message.ID == messageID || message.RelatedTaskID != "" {
			t.Fatalf("first message page leaked a Task outcome association: %+v", message)
		}
	}

	secondPage, err := fixture.store.ListMessages(ctx, identity.ownerID, identity.conversationID,
		app.PageRequest{Limit: 1, Cursor: firstPage.NextCursor})
	if err != nil || len(secondPage.Items) != 1 || secondPage.NextCursor == "" {
		t.Fatalf("second page should contain the outcome and retain the older message cursor: page=%+v err=%v", secondPage, err)
	}
	assertOutcomeRelatedTask(t, secondPage.Items, messageID, "", identity.taskID)

	thirdPage, err := fixture.store.ListMessages(ctx, identity.ownerID, identity.conversationID,
		app.PageRequest{Limit: 1, Cursor: secondPage.NextCursor})
	if err != nil || len(thirdPage.Items) != 1 {
		t.Fatalf("third page should contain the original Task request: page=%+v err=%v", thirdPage, err)
	}
	for _, message := range thirdPage.Items {
		if message.RelatedTaskID != "" {
			t.Fatalf("unrelated older message page acquired the Task outcome association: %+v", message)
		}
	}
}

func TestPostgresProjectTaskOutcomeMessageProjectsRelatedTask(t *testing.T) {
	fixture := newProjectAttachmentFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	submission := newTestTaskSubmission(t, fixture.owner.UserID, "", "project-outcome-related-task", "Project Task outcome projection.")
	submission.Task.ProjectID = fixture.projectID
	submission.Task.ConversationID = fixture.conversationID
	submission.Task.InitiatorID = fixture.owner.UserID
	submission.Message.ConversationID = fixture.conversationID
	submission.Message.ActorID = fixture.owner.UserID
	submission.Idempotency = testIdempotency(fixture.owner.UserID, "task.submit", "project-outcome-related-task")
	created, err := fixture.store.SubmitTask(ctx, submission)
	if err != nil {
		t.Fatalf("submit project Task: %v", err)
	}
	claimed, found, err := fixture.store.ClaimNextTask(ctx, "project-outcome-projection-worker", time.Minute)
	if err != nil || !found || claimed.ID != created.Task.ID {
		t.Fatalf("claim project Task: found=%t task=%q err=%v", found, claimed.ID, err)
	}
	projectTask := agentLifecycleFixture{store: fixture.store, request: app.AgentInstanceStart{Fence: app.AgentInstanceFence{
		TaskID: claimed.ID, OwnerID: claimed.OwnerID, InitiatorID: claimed.InitiatorID,
		LeaseOwner: claimed.Lease.Owner, LeaseVersion: claimed.Lease.Version,
	}}}
	messageID, _ := publishOutcomeForRelatedTaskProjection(t, projectTask)
	if _, err := fixture.store.pool.Exec(ctx, `UPDATE conversation_messages SET task_id=NULL WHERE id=$1`, messageID); err != nil {
		t.Fatalf("remove direct Task ID from project formal outcome message: %v", err)
	}
	page, err := fixture.store.ListProjectConversationMessages(ctx, fixture.owner.UserID, fixture.projectID,
		fixture.conversationID, app.PageRequest{Limit: 20})
	if err != nil {
		t.Fatalf("re-read project conversation with Task outcome message: %v", err)
	}
	assertOutcomeRelatedTask(t, page.Items, messageID, "", created.Task.ID)
}

func publishOutcomeForRelatedTaskProjection(t *testing.T, fixture agentLifecycleFixture) (string, string) {
	t.Helper()
	commitTaskTerminalDeliveryFailure(t, fixture)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	claims, err := fixture.store.ClaimTaskTerminalDeliverySources(ctx, "outcome-related-task-publisher", 30*time.Second, 1)
	if err != nil || len(claims) != 1 || claims[0].TaskID != fixture.request.Fence.TaskID {
		t.Fatalf("claim synthetic Task outcome source: claims=%+v err=%v", claims, err)
	}
	const content = "Synthetic formal Task outcome for conversation read projection."
	sealer, err := app.NewSealer(bytes.Repeat([]byte{0x6d}, 32))
	if err != nil {
		t.Fatal(err)
	}
	ciphertext, err := app.SealTaskTerminalDeliveryReply(sealer, claims[0], app.TaskTerminalDeliveryReply{
		Kind: app.TaskTerminalDeliveryReplySystemState, Text: content,
	})
	if err != nil {
		t.Fatalf("seal synthetic Task outcome reply: %v", err)
	}
	ready, changed, err := fixture.store.PersistTaskTerminalDeliveryReplyReady(ctx, claims[0], ciphertext)
	if err != nil || !changed {
		t.Fatalf("persist synthetic Task outcome reply: changed=%t err=%v", changed, err)
	}
	published, messageID, err := fixture.store.PublishTaskTerminalDeliveryReply(ctx, ready, content)
	if err != nil || !published || !domain.ValidMessageID(messageID) {
		t.Fatalf("publish synthetic Task outcome reply: published=%t message=%q err=%v", published, messageID, err)
	}
	return messageID, content
}

func assertOutcomeRelatedTask(t *testing.T, items []conversation.Message, messageID, taskID, relatedTaskID string) {
	t.Helper()
	for _, message := range items {
		if message.ID != messageID {
			continue
		}
		if message.Role != conversation.RoleAssistant || message.TaskID != taskID || message.RelatedTaskID != relatedTaskID {
			t.Fatalf("formal Task outcome message association = role:%q task:%q related:%q; want role:%q task:%q related:%q",
				message.Role, message.TaskID, message.RelatedTaskID, conversation.RoleAssistant, taskID, relatedTaskID)
		}
		return
	}
	t.Fatalf("formal Task outcome message %s is missing from the conversation page", messageID)
}
