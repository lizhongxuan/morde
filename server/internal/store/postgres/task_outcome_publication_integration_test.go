package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"
)

func TestPostgresTaskOutcomePublicationSlot(t *testing.T) {
	f := newAgentLifecycleFixture(t)
	ctx := context.Background()
	var conversationID, initiatorID string
	if err := f.store.pool.QueryRow(ctx, `SELECT conversation_id,initiator_id FROM tasks WHERE id=$1`,
		f.request.Fence.TaskID).Scan(&conversationID, &initiatorID); err != nil {
		t.Fatal(err)
	}
	ownerID, taskID := f.request.Fence.OwnerID, f.request.Fence.TaskID

	assertPublishedMessage := func(taskRevision int64, wantKind taskOutcomePublicationKind, wantMessageID, wantContent string) {
		t.Helper()
		var kind, messageID, storedTaskID, storedOwnerID, storedConversationID, storedActorID string
		var role, sourceKind, deliveryStatus, messageContent, outputKind, outputObjectID, outputState string
		var storedRevision, outputRevision int64
		var slotDigest, outputDigest, projectionDigest []byte
		err := f.store.pool.QueryRow(ctx, `SELECT slot.publication_kind,slot.message_id,slot.task_revision,
	message.task_id,message.owner_id,message.conversation_id,message.actor_id,message.role,message.source_kind,message.delivery_status,message.content,
	output.task_revision,output.output_kind,output.object_id,output.state,
	slot.content_sha256,output.output_sha256,output.projection_sha256
FROM task_outcome_publication_slots slot
JOIN conversation_messages message ON message.id=slot.message_id AND message.task_id=slot.task_id
 AND message.owner_id=slot.owner_id AND message.conversation_id=slot.conversation_id
 AND message.actor_id=slot.initiator_id AND message.role='assistant' AND message.source_kind='task'
 AND message.delivery_status='applied'
JOIN task_assistant_output_records output ON output.task_id=slot.task_id AND output.owner_id=slot.owner_id
 AND output.conversation_id=slot.conversation_id AND output.output_kind='assistant_message'
 AND output.object_id=slot.message_id AND output.task_revision=slot.task_revision AND output.state='sealed_v2'
WHERE slot.task_id=$1 AND slot.owner_id=$2 AND slot.task_revision=$3`, taskID, ownerID, taskRevision).
			Scan(&kind, &messageID, &storedRevision, &storedTaskID, &storedOwnerID, &storedConversationID, &storedActorID,
				&role, &sourceKind, &deliveryStatus, &messageContent, &outputRevision, &outputKind, &outputObjectID, &outputState,
				&slotDigest, &outputDigest, &projectionDigest)
		if err != nil {
			t.Fatalf("resolve Task outcome slot to its applied protected message at revision %d: %v", taskRevision, err)
		}
		if kind != string(wantKind) || messageID != wantMessageID || storedRevision != taskRevision ||
			storedTaskID != taskID || storedOwnerID != ownerID || storedConversationID != conversationID || storedActorID != initiatorID ||
			role != string(conversation.RoleAssistant) || sourceKind != "task" || deliveryStatus != string(conversation.DeliveryApplied) ||
			outputRevision != taskRevision || outputKind != taskAssistantOutputKindMessage || outputObjectID != messageID || outputState != taskAssistantOutputStateSealed {
			t.Fatalf("published outcome identity mismatch: kind=%q message=%q revision=%d task=%q owner=%q conversation=%q actor=%q message=%s/%s/%s output=%d/%s/%s/%s",
				kind, messageID, storedRevision, storedTaskID, storedOwnerID, storedConversationID, storedActorID,
				role, sourceKind, deliveryStatus, outputRevision, outputKind, outputObjectID, outputState)
		}
		wantDigest := sha256.Sum256([]byte(wantContent))
		projectedDigest := sha256.Sum256([]byte(messageContent))
		if !bytes.Equal(slotDigest, wantDigest[:]) || !bytes.Equal(outputDigest, wantDigest[:]) || !bytes.Equal(projectionDigest, projectedDigest[:]) {
			t.Fatalf("published outcome digest mismatch at revision %d: slot=%x output=%x projection=%x",
				taskRevision, slotDigest, outputDigest, projectionDigest)
		}
	}
	insertOutcomeMessage := func(tx pgx.Tx, taskRevision int64, messageID, content string) error {
		identity := taskAssistantOutputIdentity(taskAssistantOutputKindMessage, ownerID, taskID, conversationID, messageID, "", taskRevision)
		record, err := f.store.sealTaskAssistantOutput(identity, content)
		if err != nil {
			return err
		}
		if err := f.store.saveTaskAssistantOutput(ctx, tx, identity, record); err != nil {
			return err
		}
		return insertMessage(ctx, tx, conversation.Message{ID: messageID, OwnerID: ownerID, ActorID: initiatorID,
			ConversationID: conversationID, Role: conversation.RoleAssistant, Content: record.Projection, TaskID: taskID,
			SourceKind: "task", DeliveryStatus: conversation.DeliveryApplied})
	}
	commit := func(taskRevision int64, kind taskOutcomePublicationKind, sourceType, sourceKey, messageID, content string) (taskOutcomePublicationResult, error) {
		var publication taskOutcomePublicationResult
		err := f.store.WithTx(ctx, func(tx pgx.Tx) error {
			var err error
			publication, err = claimTaskOutcomePublicationSlotInTx(ctx, tx, ownerID, taskID, taskRevision,
				kind, sourceType, sourceKey, messageID, content)
			if err != nil || publication.Disposition != taskOutcomePublicationClaimed {
				return err
			}
			return insertOutcomeMessage(tx, taskRevision, messageID, content)
		})
		return publication, err
	}

	t.Run("insert and same source replay", func(t *testing.T) {
		messageID := mustID(t, domain.NewMessageID)
		content := "Initial staged outcome."
		result, err := commit(0, taskOutcomePublicationStage, "terminal_failure", "delivery-1", messageID, content)
		if err != nil || result.Disposition != taskOutcomePublicationClaimed || result.MessageID != messageID {
			t.Fatalf("claim stage outcome: result=%+v err=%v", result, err)
		}
		assertPublishedMessage(0, taskOutcomePublicationStage, messageID, content)
		var replay taskOutcomePublicationResult
		err = f.store.WithTx(ctx, func(tx pgx.Tx) error {
			var err error
			replay, err = claimTaskOutcomePublicationSlotInTx(ctx, tx, ownerID, taskID, 0,
				taskOutcomePublicationStage, "terminal_failure", "delivery-1", messageID, content)
			return err
		})
		if err != nil || replay.Disposition != taskOutcomePublicationReplay || replay.MessageID != messageID {
			t.Fatalf("replay same stage outcome: result=%+v err=%v", replay, err)
		}
		otherMessage := mustID(t, domain.NewMessageID)
		err = f.store.WithTx(ctx, func(tx pgx.Tx) error {
			_, err := claimTaskOutcomePublicationSlotInTx(ctx, tx, ownerID, taskID, 0,
				taskOutcomePublicationStage, "terminal_failure", "delivery-1", otherMessage, content)
			return err
		})
		if domain.CodeOf(err) != domain.CodeIdempotencyConflict {
			t.Fatalf("replay with a different message ID error=%v, want idempotency conflict", err)
		}
		err = f.store.WithTx(ctx, func(tx pgx.Tx) error {
			_, err := claimTaskOutcomePublicationSlotInTx(ctx, tx, ownerID, taskID, 0,
				taskOutcomePublicationStage, "terminal_failure", "delivery-1", messageID, "Changed staged outcome.")
			return err
		})
		if domain.CodeOf(err) != domain.CodeIdempotencyConflict {
			t.Fatalf("replay with changed content error=%v, want idempotency conflict", err)
		}
	})

	t.Run("final replaces stage", func(t *testing.T) {
		messageID := mustID(t, domain.NewMessageID)
		content := "Stage to be replaced."
		if result, err := commit(1, taskOutcomePublicationStage, "terminal_cancellation", "delivery-2", messageID, content); err != nil ||
			result.Disposition != taskOutcomePublicationClaimed {
			t.Fatalf("claim initial stage: result=%+v err=%v", result, err)
		}
		assertPublishedMessage(1, taskOutcomePublicationStage, messageID, content)
		finalID := mustID(t, domain.NewMessageID)
		finalContent := "Reviewed final result."
		result, err := commit(1, taskOutcomePublicationFinal, "conversation_result_review", "batch-2", finalID, finalContent)
		if err != nil || result.Disposition != taskOutcomePublicationClaimed || result.MessageID != finalID {
			t.Fatalf("replace stage with final: result=%+v err=%v", result, err)
		}
		var kind, sourceType, sourceKey, storedMessageID string
		if err := f.store.pool.QueryRow(ctx, `SELECT publication_kind,source_type,source_key,message_id
		FROM task_outcome_publication_slots WHERE task_id=$1 AND task_revision=1`, taskID).
			Scan(&kind, &sourceType, &sourceKey, &storedMessageID); err != nil {
			t.Fatal(err)
		}
		if kind != string(taskOutcomePublicationFinal) || sourceType != "conversation_result_review" ||
			sourceKey != "batch-2" || storedMessageID != finalID {
			t.Fatalf("slot after final upgrade = kind:%s source:%s/%s message:%s", kind, sourceType, sourceKey, storedMessageID)
		}
		assertPublishedMessage(1, taskOutcomePublicationFinal, finalID, finalContent)
	})

	t.Run("stage suppressed by final", func(t *testing.T) {
		messageID := mustID(t, domain.NewMessageID)
		content := "Final result."
		if result, err := commit(2, taskOutcomePublicationFinal, "conversation_result_review", "batch-3", messageID, content); err != nil ||
			result.Disposition != taskOutcomePublicationClaimed {
			t.Fatalf("claim final: result=%+v err=%v", result, err)
		}
		assertPublishedMessage(2, taskOutcomePublicationFinal, messageID, content)
		stageID := mustID(t, domain.NewMessageID)
		var result taskOutcomePublicationResult
		err := f.store.WithTx(ctx, func(tx pgx.Tx) error {
			var err error
			result, err = claimTaskOutcomePublicationSlotInTx(ctx, tx, ownerID, taskID, 2,
				taskOutcomePublicationStage, "late_validation", "delivery-3", stageID, "Late validation stage.")
			return err
		})
		if err != nil || result.Disposition != taskOutcomePublicationSuperseded || result.MessageID != messageID {
			t.Fatalf("suppress stage behind final: result=%+v err=%v", result, err)
		}
	})

	t.Run("different source at same level conflicts", func(t *testing.T) {
		messageID := mustID(t, domain.NewMessageID)
		if result, err := commit(3, taskOutcomePublicationStage, "terminal_failure", "delivery-4a", messageID, "One stage."); err != nil ||
			result.Disposition != taskOutcomePublicationClaimed {
			t.Fatalf("claim first stage: result=%+v err=%v", result, err)
		}
		otherMessage := mustID(t, domain.NewMessageID)
		err := f.store.WithTx(ctx, func(tx pgx.Tx) error {
			_, err := claimTaskOutcomePublicationSlotInTx(ctx, tx, ownerID, taskID, 3,
				taskOutcomePublicationStage, "waiting_unknown", "delivery-4b", otherMessage, "Another stage.")
			return err
		})
		if domain.CodeOf(err) != domain.CodeConflict {
			t.Fatalf("different same-rank source error=%v, want conflict", err)
		}
	})

	t.Run("concurrent stage and final choose one final slot", func(t *testing.T) {
		type attempt struct {
			kind      taskOutcomePublicationKind
			source    string
			key       string
			messageID string
			content   string
		}
		type outcome struct {
			attempt
			publication taskOutcomePublicationResult
			err         error
		}
		stage := attempt{kind: taskOutcomePublicationStage, source: "waiting_unknown", key: "delivery-concurrent",
			messageID: mustID(t, domain.NewMessageID), content: "Concurrent stage outcome."}
		final := attempt{kind: taskOutcomePublicationFinal, source: "conversation_result_review", key: "batch-concurrent",
			messageID: mustID(t, domain.NewMessageID), content: "Concurrent final outcome."}
		start := make(chan struct{})
		outcomes := make(chan outcome, 2)
		var workers sync.WaitGroup
		for _, value := range []attempt{stage, final} {
			workers.Add(1)
			go func(value attempt) {
				defer workers.Done()
				<-start
				var publication taskOutcomePublicationResult
				err := f.store.WithTx(ctx, func(tx pgx.Tx) error {
					var err error
					publication, err = claimTaskOutcomePublicationSlotInTx(ctx, tx, ownerID, taskID, 4,
						value.kind, value.source, value.key, value.messageID, value.content)
					if err != nil || publication.Disposition != taskOutcomePublicationClaimed {
						return err
					}
					return insertOutcomeMessage(tx, 4, value.messageID, value.content)
				})
				outcomes <- outcome{attempt: value, publication: publication, err: err}
			}(value)
		}
		close(start)
		workers.Wait()
		close(outcomes)
		var stageDisposition taskOutcomePublicationDisposition
		var finalDisposition taskOutcomePublicationDisposition
		for value := range outcomes {
			if value.err != nil {
				t.Fatalf("concurrent %s publication: %v", value.kind, value.err)
			}
			switch value.kind {
			case taskOutcomePublicationStage:
				stageDisposition = value.publication.Disposition
			case taskOutcomePublicationFinal:
				finalDisposition = value.publication.Disposition
			}
		}
		if stageDisposition != taskOutcomePublicationClaimed && stageDisposition != taskOutcomePublicationSuperseded {
			t.Fatalf("concurrent stage disposition = %q", stageDisposition)
		}
		if finalDisposition != taskOutcomePublicationClaimed {
			t.Fatalf("concurrent final disposition = %q, want claimed", finalDisposition)
		}
		var kind, sourceKey, storedMessageID string
		if err := f.store.pool.QueryRow(ctx, `SELECT publication_kind,source_key,message_id
FROM task_outcome_publication_slots WHERE task_id=$1 AND task_revision=4`, taskID).
			Scan(&kind, &sourceKey, &storedMessageID); err != nil {
			t.Fatal(err)
		}
		if kind != string(taskOutcomePublicationFinal) || sourceKey != final.key || storedMessageID != final.messageID {
			t.Fatalf("concurrent outcome slot = %s/%s/%s; want final %s/%s", kind, sourceKey, storedMessageID, final.key, final.messageID)
		}
		assertPublishedMessage(4, taskOutcomePublicationFinal, final.messageID, final.content)
		var stageMessageVisible bool
		if err := f.store.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM conversation_messages WHERE id=$1)`, stage.messageID).
			Scan(&stageMessageVisible); err != nil {
			t.Fatal(err)
		}
		if stageMessageVisible != (stageDisposition == taskOutcomePublicationClaimed) {
			t.Fatalf("stage message visibility=%t disposition=%q", stageMessageVisible, stageDisposition)
		}
	})
}
