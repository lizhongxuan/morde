package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"
)

func TestProgressContractMigrationPreservesAcceptedWork(t *testing.T) {
	ctx := context.Background()
	f := newRouteActionsTestFixture(t)
	prior := f.receive(t, "progress-old-task", "Previously accepted Task", app.ConversationRoutingInput{})
	snapshot, err := f.store.LoadConversationRouteSnapshot(ctx, prior)
	if err != nil {
		t.Fatal(err)
	}
	snapshot.Context.ModelID = prior.Input.ModelID
	if err := f.store.ApplyConversationRoute(ctx, prior, snapshot, app.ConversationRouteDecision{Action: app.ConversationRouteNew}); err != nil {
		t.Fatal(err)
	}
	var oldTask string
	if err := f.store.pool.QueryRow(ctx, `SELECT task_id FROM conversation_messages WHERE id=$1`, prior.Message.ID).Scan(&oldTask); err != nil {
		t.Fatal(err)
	}
	processing := f.receiveMainAgent(t, "progress-old-message", "Previously accepted message", app.ConversationRoutingInput{})
	provider, closeProvider, err := newMigrationProvider(f.store.pool)
	if err != nil {
		t.Fatal(err)
	}
	defer closeProvider()
	if _, err := provider.DownTo(ctx, 348); err != nil {
		t.Fatalf("restore pre-progress schema: %v", err)
	}
	if _, err := provider.UpTo(ctx, 349); err != nil {
		t.Fatalf("migrate progress contract: %v", err)
	}
	var oldTaskVersion, oldRouteVersion int16
	if err := f.store.pool.QueryRow(ctx, `SELECT progress_contract_version FROM tasks WHERE id=$1`, oldTask).Scan(&oldTaskVersion); err != nil {
		t.Fatal(err)
	}
	if err := f.store.pool.QueryRow(ctx, `SELECT progress_contract_version FROM conversation_message_routes WHERE message_id=$1`, processing.Message.ID).Scan(&oldRouteVersion); err != nil {
		t.Fatal(err)
	}
	if oldTaskVersion != 0 || oldRouteVersion != 0 {
		t.Fatalf("old work changed contract: task=%d route=%d", oldTaskVersion, oldRouteVersion)
	}
	for _, query := range []struct{ sql, id string }{
		{`UPDATE tasks SET progress_contract_version=1 WHERE id=$1`, oldTask},
		{`UPDATE conversation_message_routes SET progress_contract_version=1 WHERE message_id=$1`, processing.Message.ID},
	} {
		if _, err := f.store.pool.Exec(ctx, query.sql, query.id); err == nil {
			t.Fatal("accepted work changed its progress contract")
		}
	}

	// New-contract work is inserted explicitly; the old default remains 0.
	taskID := mustID(t, domain.NewTaskID)
	_, err = f.store.pool.Exec(ctx, `INSERT INTO tasks
(id,owner_id,initiator_id,conversation_id,model_id,objective,status,auth_kind,auth_token_id,auth_expires_at,
 budget_active_seconds,budget_tool_calls,budget_model_tokens,execution_location,progress_contract_version,execution_epoch)
VALUES ($1,$2,$2,$3,'p1234567','Synthetic task','queued','session',$4,$5,600,10,500,'server',1,
 (SELECT epoch FROM owner_execution_controls WHERE owner_id=$2))`,
		taskID, f.ownerID, f.conversation.ID, f.authorization.TokenID, f.authorization.ExpiresAt)
	if err != nil {
		t.Fatalf("insert explicit new Task contract: %v", err)
	}
	// Copy the prior fixture's genuine personal-conversation manifest and
	// rebind its origin message so this synthetic Task is claimable without
	// bypassing the normal context validation.
	if _, err := f.store.pool.Exec(ctx, `INSERT INTO task_events(task_id,sequence,event_type,payload)
SELECT $2,sequence,event_type,payload FROM task_events WHERE task_id=$1 AND sequence=1`, oldTask, taskID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.pool.Exec(ctx, `UPDATE tasks SET event_seq=1 WHERE id=$1`, taskID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.pool.Exec(ctx, `UPDATE conversation_messages SET task_id=$2 WHERE id=$1`, prior.Message.ID, taskID); err != nil {
		t.Fatal(err)
	}
	details, err := f.store.GetTask(ctx, taskID, f.ownerID)
	if err != nil || details.Task.ProgressContractVersion != 1 {
		t.Fatalf("Task read lost its fixed contract: %+v err=%v", details.Task, err)
	}
	if _, err := f.store.pool.Exec(ctx, `UPDATE tasks SET status='failed',finished_at=clock_timestamp() WHERE id=$1`, oldTask); err != nil {
		t.Fatal(err)
	}
	firstTaskClaim, found, err := f.store.ClaimNextTask(ctx, "progress-task-worker", time.Minute)
	if err != nil || !found || firstTaskClaim.ID != taskID || firstTaskClaim.ProgressContractVersion != 1 {
		var eligibility string
		_ = f.store.pool.QueryRow(ctx, `SELECT json_build_object('status',t.status,'waiting',t.waiting_reason,
'revision',t.current_revision,'desired',t.desired_revision,'epoch',t.execution_epoch,'gate',ec.state,'gate_epoch',ec.epoch,
'location',t.execution_location,'host',t.host_id,'workspace',t.workspace_id)::text FROM tasks t
LEFT JOIN owner_execution_controls ec ON ec.owner_id=t.initiator_id WHERE t.id=$1`, taskID).Scan(&eligibility)
		t.Fatalf("Task claim lost its fixed contract: %+v found=%t err=%v eligibility=%s", firstTaskClaim, found, err, eligibility)
	}
	if _, err := f.store.pool.Exec(ctx, `UPDATE tasks SET lease_expires_at=clock_timestamp()-interval '1 second',
runtime_lease_safe_after=clock_timestamp()-interval '1 second' WHERE id=$1`, taskID); err != nil {
		t.Fatal(err)
	}
	reclaimed, found, err := f.store.ClaimNextTask(ctx, "progress-recovery-worker", time.Minute)
	if err != nil || !found || reclaimed.ID != taskID || reclaimed.ProgressContractVersion != 1 || reclaimed.Lease.Version <= firstTaskClaim.Lease.Version {
		t.Fatalf("Task recovery changed contract: %+v found=%t err=%v", reclaimed, found, err)
	}
	clientID := "progress-new-message"
	hash := sha256.Sum256([]byte(clientID))
	input := app.ConversationRoutingInput{ModelID: "p1234567"}
	metadata, _ := json.Marshal(input)
	authorization, _ := json.Marshal(f.authorization)
	message := conversation.Message{ID: mustID(t, domain.NewMessageID), OwnerID: f.ownerID, ActorID: f.ownerID,
		ConversationID: f.conversation.ID, Role: conversation.RoleUser, Content: clientID, ModelID: input.ModelID,
		SourceKind: "conversation", DeliveryStatus: conversation.DeliveryPending}
	if err := f.store.WithTx(ctx, func(tx pgx.Tx) error {
		if err := insertMessage(ctx, tx, message); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO conversation_message_routes
(service_instance_id,owner_id,actor_id,conversation_id,message_id,client_message_id,request_hash,request_metadata,authorization_snapshot,
 execution_version,main_agent_tools_enabled,progress_contract_version)
VALUES ($1::uuid,$2,$2,$3,$4,$5,$6,$7::jsonb,$8::jsonb,2,true,1)`, f.instanceID, f.ownerID, f.conversation.ID,
			message.ID, clientID, hash[:], metadata, authorization)
		return err
	}); err != nil {
		t.Fatalf("insert explicit new message contract: %v", err)
	}
	if err := f.store.ReleaseConversationRoute(ctx, processing); err != nil {
		t.Fatal(err)
	}
	// The earlier old message is now pending; release it so the new receipt can be claimed.
	oldAgain, found, err := f.store.ClaimConversationRoute(ctx, "progress-old-worker", time.Minute)
	if err != nil || !found || oldAgain.Message.ID != processing.Message.ID || oldAgain.ProgressContractVersion != 0 {
		t.Fatalf("old claim changed contract: %+v found=%t err=%v", oldAgain, found, err)
	}
	oldSnapshot, err := f.store.LoadConversationRouteSnapshot(ctx, oldAgain)
	if err != nil {
		t.Fatal(err)
	}
	oldSnapshot.Context.ModelID = oldAgain.Input.ModelID
	if err := f.store.ApplyConversationRoute(ctx, oldAgain, oldSnapshot, app.ConversationRouteDecision{Action: app.ConversationRouteReply, Reply: "done"}); err != nil {
		t.Fatal(err)
	}
	newClaim, found, err := f.store.ClaimConversationRoute(ctx, "progress-new-worker", time.Minute)
	if err != nil || !found || newClaim.Message.ID != message.ID || newClaim.ProgressContractVersion != 1 {
		t.Fatalf("new claim lost contract: %+v found=%t err=%v", newClaim, found, err)
	}
	if _, err := provider.DownTo(ctx, 348); err == nil {
		t.Fatal("rollback removed an in-use new progress contract")
	}
}
