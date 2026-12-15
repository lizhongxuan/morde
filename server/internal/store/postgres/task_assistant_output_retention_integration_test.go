package postgres

import (
	"context"
	"crypto/sha256"
	"testing"

	"morde/server/internal/app"
	"morde/server/internal/domain"
)

func TestExpireTaskAssistantOutputAfterQuietPeriodAndReferenceRelease(t *testing.T) {
	ctx := context.Background()
	f := newRouteActionsTestFixture(t)
	claim := f.receive(t, "output-retention-001", "finish this test task", app.ConversationRoutingInput{})
	snapshot, err := f.store.LoadConversationRouteSnapshot(ctx, claim)
	if err != nil {
		t.Fatal(err)
	}
	snapshot.Context.ModelID = claim.Input.ModelID
	if err := f.store.ApplyConversationRoute(ctx, claim, snapshot, app.ConversationRouteDecision{Action: app.ConversationRouteNew}); err != nil {
		t.Fatal(err)
	}
	var taskID string
	var revision int64
	if err := f.store.pool.QueryRow(ctx, `SELECT task.id,task.current_revision FROM tasks task
JOIN conversation_messages message ON message.task_id=task.id WHERE message.id=$1`, claim.Message.ID).Scan(&taskID, &revision); err != nil {
		t.Fatal(err)
	}
	identity := taskAssistantOutputIdentity(taskAssistantOutputKindResult, f.ownerID, taskID, claim.Message.ConversationID, "", "", revision)
	const secret = "api_key=sk-test-output-retention-secret"
	sealed, err := app.SealTaskAssistantOutput(f.store.operationResultSealer.Load(), identity, secret)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := f.store.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.saveTaskAssistantOutput(ctx, tx, identity, sealed); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	var messageSequence int64
	if err := tx.QueryRow(ctx, `UPDATE conversations SET message_seq=message_seq+1 WHERE id=$1 RETURNING message_seq`,
		claim.Message.ConversationID).Scan(&messageSequence); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	messageID := mustID(t, domain.NewMessageID)
	turnID := mustID(t, domain.NewStepID)
	messageIdentity := taskAssistantOutputIdentity(taskAssistantOutputKindMessage, f.ownerID, taskID,
		claim.Message.ConversationID, messageID, "", revision)
	messageOutput, err := app.SealTaskAssistantOutput(f.store.operationResultSealer.Load(), messageIdentity, secret)
	if err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if err := f.store.saveTaskAssistantOutput(ctx, tx, messageIdentity, messageOutput); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	snapshotIdentity := taskAssistantOutputIdentity(taskAssistantOutputKindSnapshot, f.ownerID, taskID,
		claim.Message.ConversationID, messageID, turnID, revision)
	snapshotOutput, err := app.SealTaskAssistantOutput(f.store.operationResultSealer.Load(), snapshotIdentity, secret)
	if err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if err := f.store.saveTaskAssistantOutput(ctx, tx, snapshotIdentity, snapshotOutput); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO conversation_messages
(id,conversation_id,owner_id,role,content,task_id,model_id,source_kind,sequence)
VALUES ($1,$2,$3,'assistant',$4,$5,$6,'task',$7)`, messageID, claim.Message.ConversationID, f.ownerID,
		messageOutput.Projection, taskID, claim.Input.ModelID, messageSequence); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO task_assistant_message_snapshots
(task_id,message_id,turn_id,content,status,message_sequence,task_revision)
VALUES ($1,$2,$3,$4,'completed',$5,$6)`, taskID, messageID, turnID, snapshotOutput.Projection, messageSequence, revision); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE tasks SET result=$2,status='completed',finished_at=clock_timestamp()-interval '100 days',
updated_at=clock_timestamp()-interval '100 days',lease_owner='',lease_expires_at=NULL,current_revision=desired_revision WHERE id=$1`,
		taskID, sealed.Projection); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE task_events SET created_at=clock_timestamp()-interval '100 days' WHERE task_id=$1`, taskID); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	var projection string
	if err := f.store.pool.QueryRow(ctx, `SELECT result FROM tasks WHERE id=$1`, taskID).Scan(&projection); err != nil {
		t.Fatal(err)
	}
	if projection == "" || projection == secret {
		t.Fatalf("Task result projection = %q, want nonempty redacted output", projection)
	}
	if expired, err := f.store.ExpireTaskAssistantOutputs(ctx, 10); err != nil || expired != 0 {
		t.Fatalf("recent output cleanup = %d, %v; want 0, nil", expired, err)
	}

	if _, err := f.store.pool.Exec(ctx, `UPDATE task_assistant_output_records
SET created_at=clock_timestamp()-interval '100 days',updated_at=clock_timestamp()-interval '100 days'
WHERE task_id=$1`, taskID); err != nil {
		t.Fatal(err)
	}
	checkpointDigest := sha256.Sum256([]byte("retained checkpoint"))
	if _, err := f.store.pool.Exec(ctx, `INSERT INTO task_agent_sessions
(task_id,owner_id,session_id,checkpoint_through_seq,checkpoint_digest)
VALUES ($1,$2,'retained-session',0,$3)`, taskID, f.ownerID, checkpointDigest[:]); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.pool.Exec(ctx, `INSERT INTO task_agent_checkpoints
(task_id,owner_id,agent_instance_id,agent_generation,agent_session_id,agent_root_session_id,from_seq,through_seq,digest,ciphertext,engine_version,profile_version,auth_version,lease_version,created_at)
VALUES ($1,$2,'retained-agent',1,'retained-session','retained-session',0,0,$3,decode('01','hex'),'engine','profile',1,1,clock_timestamp()-interval '100 days')`,
		taskID, f.ownerID, checkpointDigest[:]); err != nil {
		t.Fatal(err)
	}
	if expired, err := f.store.ExpireTaskAssistantOutputs(ctx, 10); err != nil || expired != 0 {
		t.Fatalf("checkpoint-referenced output cleanup = %d, %v; want 0, nil", expired, err)
	}
	if _, err := f.store.pool.Exec(ctx, `DELETE FROM task_agent_checkpoints WHERE task_id=$1`, taskID); err != nil {
		t.Fatal(err)
	}
	if expired, err := f.store.ExpireTaskAssistantOutputs(ctx, 10); err != nil || expired != 3 {
		t.Fatalf("released output cleanup = %d, %v; want result, message, and snapshot (3), nil", expired, err)
	}
	var state string
	var ciphertext, digest, projectionDigest []byte
	if err := f.store.pool.QueryRow(ctx, `SELECT state,output_ciphertext,output_sha256,projection_sha256 FROM task_assistant_output_records
WHERE task_id=$1 AND output_kind='task_result' AND object_id='' AND task_revision=$2`, taskID, revision).Scan(&state, &ciphertext, &digest, &projectionDigest); err != nil {
		t.Fatal(err)
	}
	if state != "expired_v1" || len(ciphertext) != 96 || len(digest) != sha256.Size || len(projectionDigest) != sha256.Size {
		t.Fatalf("expired output record state=%q ciphertext=%d digest=%d projection_digest=%d", state, len(ciphertext), len(digest), len(projectionDigest))
	}
	if err := app.VerifyTaskAssistantOutputExpiryProof(f.store.operationResultSealer.Load(), identity, ciphertext, digest, projectionDigest); err != nil {
		t.Fatalf("authenticated expiry proof: %v", err)
	}
	if opened, found, err := f.store.readTaskAssistantOutput(ctx, f.store.pool, identity, projection); err == nil || !found || opened != "" {
		t.Fatalf("expired output reopen = %q found=%t err=%v", opened, found, err)
	}
	if displayed, found, err := f.store.readTaskAssistantOutputProjection(ctx, f.store.pool, identity, projection); err != nil || !found || displayed != projection {
		t.Fatalf("expired output projection = %q found=%t err=%v; want retained projection", displayed, found, err)
	}
	details, err := f.store.GetTask(ctx, taskID, f.ownerID)
	if err != nil || details.Task.Result != projection || details.AssistantMessage == nil || details.AssistantMessage.Message.Content != projection {
		t.Fatalf("expired Task history read lost projection: result=%q snapshot=%+v err=%v", details.Task.Result, details.AssistantMessage, err)
	}
	page, err := f.store.ListMessages(ctx, f.ownerID, claim.Message.ConversationID, app.PageRequest{Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	var foundMessage bool
	for _, item := range page.Items {
		if item.ID == messageID {
			foundMessage = true
			if item.Content != projection {
				t.Fatalf("expired conversation message = %q; want redacted projection", item.Content)
			}
		}
	}
	if !foundMessage {
		t.Fatal("expired assistant message was lost from conversation history")
	}
	if expired, err := f.store.ExpireTaskAssistantOutputs(ctx, 10); err != nil || expired != 0 {
		t.Fatalf("repeat expired output cleanup = %d, %v; want 0, nil", expired, err)
	}
}
