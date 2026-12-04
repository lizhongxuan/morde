package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"testing"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"
)

func TestConversationRouteCreatesIdempotentFollowupForTerminalTask(t *testing.T) {
	f := newRouteActionsTestFixture(t)
	ctx := context.Background()
	prior := f.receive(t, "terminal-followup-prior", "Complete the first request and preserve its outcome.", app.ConversationRoutingInput{})
	priorSnapshot, err := f.store.LoadConversationRouteSnapshot(ctx, prior)
	if err != nil {
		t.Fatal(err)
	}
	priorSnapshot.Context.ModelID = prior.Input.ModelID
	if err := f.store.ApplyConversationRoute(ctx, prior, priorSnapshot,
		app.ConversationRouteDecision{Action: app.ConversationRouteNew, ExplicitNew: true}); err != nil {
		t.Fatalf("route original Task: %v", err)
	}
	var priorTaskID string
	if err := f.store.pool.QueryRow(ctx, `SELECT task_id FROM conversation_messages WHERE id=$1`, prior.Message.ID).Scan(&priorTaskID); err != nil {
		t.Fatalf("read original Task association: %v", err)
	}
	operationID := mustID(t, domain.NewOperationID)
	operationDigest := sha256.Sum256([]byte("preserve unresolved operation"))
	if _, err := f.store.pool.Exec(ctx, `INSERT INTO task_mcp_connector_operations
(id,task_id,owner_id,connector_id,builtin_service,connector_revision,credential_version,grant_version,lease_version,
 host_id,workspace_id,binding_version,task_revision,call_id,operation_key,tool_name,request_hash,status)
VALUES ($1,$2,$3,'k1234567',NULL,1,0,1,1,'','',0,0,NULL,$4,'test.unknown',$5,'unknown')`, operationID,
		priorTaskID, f.ownerID, "followup-unknown-"+operationID, operationDigest[:]); err != nil {
		t.Fatalf("seed unresolved operation on original Task: %v", err)
	}
	expiredOperationID := mustID(t, domain.NewOperationID)
	expiredKey := "followup-expired-" + expiredOperationID
	expiredRequestHash := sha256.Sum256([]byte("previous completed operation"))
	identity := operationResultIdentity{Kind: operationResultKindMCP, OwnerID: f.ownerID, TaskID: priorTaskID,
		OperationID: expiredOperationID, OperationKey: expiredKey, RequestHash: expiredRequestHash[:]}
	sealed, err := f.store.encodeOperationResult(identity, "synthetic previous tool result")
	if err != nil {
		t.Fatal(err)
	}
	expired, err := f.store.expireOperationResult(identity, sealed)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.pool.Exec(ctx, `INSERT INTO task_mcp_connector_operations
(id,task_id,owner_id,connector_id,builtin_service,connector_revision,credential_version,grant_version,lease_version,
 host_id,workspace_id,binding_version,task_revision,call_id,operation_key,tool_name,request_hash,status,
 result,result_format,result_ciphertext,result_sha256)
VALUES ($1,$2,$3,'k1234567',NULL,1,0,1,1,'','',0,0,NULL,$4,'test.completed',$5,'succeeded','',$6,$7,$8)`,
		expiredOperationID, priorTaskID, f.ownerID, expiredKey, expiredRequestHash[:], expired.Format, expired.Ciphertext, expired.SHA256); err != nil {
		t.Fatalf("seed expired completed operation on original Task: %v", err)
	}
	if _, err := f.store.pool.Exec(ctx, `UPDATE tasks SET status='completed',result='original terminal result',
finished_at=clock_timestamp(),lease_owner='',lease_expires_at=NULL WHERE id=$1`, priorTaskID); err != nil {
		t.Fatalf("make original Task terminal: %v", err)
	}

	const followupClientID = "terminal-followup-child"
	followupContent := "Continue with this explicit new request, without rewriting the previous result."
	input := app.ConversationRoutingInput{PreviousClientMessageID: "terminal-followup-prior"}
	followup := f.receive(t, followupClientID, followupContent, input)
	followupSnapshot, err := f.store.LoadConversationRouteSnapshot(ctx, followup)
	if err != nil {
		t.Fatal(err)
	}
	if followupSnapshot.PreviousRoutingState != "routed" || followupSnapshot.PreviousTaskID != priorTaskID {
		t.Fatalf("causal predecessor = state %q Task %q, want routed Task %q", followupSnapshot.PreviousRoutingState,
			followupSnapshot.PreviousTaskID, priorTaskID)
	}
	followupSnapshot.Context.ModelID = followup.Input.ModelID
	if err := f.store.ApplyConversationRoute(ctx, followup, followupSnapshot,
		app.ConversationRouteDecision{Action: app.ConversationRouteNew, ExplicitNew: true}); err != nil {
		t.Fatalf("route terminal follow-up Task: %v", err)
	}
	var followupTaskID string
	if err := f.store.pool.QueryRow(ctx, `SELECT task_id FROM conversation_messages WHERE id=$1`, followup.Message.ID).Scan(&followupTaskID); err != nil {
		t.Fatalf("read follow-up Task association: %v", err)
	}
	if followupTaskID == priorTaskID {
		t.Fatalf("follow-up reused terminal Task %q", priorTaskID)
	}
	var linkedPreviousTaskID, linkedFollowupTaskID string
	if err := f.store.pool.QueryRow(ctx, `SELECT previous_task_id,followup_task_id FROM task_followup_links
WHERE source_message_id=$1`, followup.Message.ID).Scan(&linkedPreviousTaskID, &linkedFollowupTaskID); err != nil {
		t.Fatalf("read persisted follow-up association: %v", err)
	}
	if linkedPreviousTaskID != priorTaskID || linkedFollowupTaskID != followupTaskID {
		t.Fatalf("follow-up link = %s -> %s, want %s -> %s", linkedPreviousTaskID, linkedFollowupTaskID,
			priorTaskID, followupTaskID)
	}

	var priorStatus, priorResult string
	var unknownOperationCount int
	if err := f.store.pool.QueryRow(ctx, `SELECT status,result FROM tasks WHERE id=$1`, priorTaskID).Scan(&priorStatus, &priorResult); err != nil {
		t.Fatal(err)
	}
	if err := f.store.pool.QueryRow(ctx, `SELECT count(*) FROM task_mcp_connector_operations
WHERE task_id=$1 AND id=$2 AND status='unknown'`, priorTaskID, operationID).Scan(&unknownOperationCount); err != nil {
		t.Fatal(err)
	}
	if priorStatus != "completed" || priorResult != "original terminal result" || unknownOperationCount != 1 {
		t.Fatalf("creating follow-up changed original evidence: status=%q result=%q unknown_operations=%d",
			priorStatus, priorResult, unknownOperationCount)
	}
	var expiredFormat, expiredBody string
	var storedProof, storedDigest []byte
	if err := f.store.pool.QueryRow(ctx, `SELECT result_format,result,result_ciphertext,result_sha256
FROM task_mcp_connector_operations WHERE task_id=$1 AND id=$2`, priorTaskID, expiredOperationID).
		Scan(&expiredFormat, &expiredBody, &storedProof, &storedDigest); err != nil {
		t.Fatal(err)
	}
	if expiredFormat != operationResultFormatExpiredV1 || expiredBody != "" ||
		!bytes.Equal(storedProof, expired.Ciphertext) || !bytes.Equal(storedDigest, expired.SHA256) {
		t.Fatal("follow-up changed the original operation's expired proof")
	}
	var copiedOperations int
	if err := f.store.pool.QueryRow(ctx, `SELECT count(*) FROM task_mcp_connector_operations WHERE task_id=$1`, followupTaskID).
		Scan(&copiedOperations); err != nil || copiedOperations != 0 {
		t.Fatalf("follow-up copied prior operation evidence: count=%d err=%v", copiedOperations, err)
	}

	requestHash := sha256.Sum256([]byte(followupClientID))
	replayed, wasReplay, err := f.store.AcceptConversationMessage(ctx, app.ConversationMessageReceipt{
		Message: conversation.Message{ID: mustID(t, domain.NewMessageID), OwnerID: f.ownerID, ActorID: f.ownerID,
			ConversationID: f.conversation.ID, Role: conversation.RoleUser, Content: followupContent},
		ServiceInstanceID: f.instanceID, ClientID: followupClientID, RequestHash: requestHash[:],
		Input: input, Authorization: f.authorization,
	})
	if err != nil || !wasReplay || replayed.ID != followup.Message.ID {
		t.Fatalf("replay accepted message = %q replay=%t err=%v, want original %q", replayed.ID, wasReplay, err, followup.Message.ID)
	}
	var linkCount, sourceTaskCount int
	if err := f.store.pool.QueryRow(ctx, `SELECT count(*) FROM task_followup_links WHERE source_message_id=$1`,
		followup.Message.ID).Scan(&linkCount); err != nil {
		t.Fatal(err)
	}
	if err := f.store.pool.QueryRow(ctx, `SELECT count(*) FROM conversation_messages WHERE id=$1 AND task_id=$2`,
		followup.Message.ID, followupTaskID).Scan(&sourceTaskCount); err != nil {
		t.Fatal(err)
	}
	if linkCount != 1 || sourceTaskCount != 1 {
		t.Fatalf("replayed follow-up produced %d links and %d source-task associations; want one each", linkCount, sourceTaskCount)
	}
}

func TestConversationRouteDoesNotLinkActiveOrNonExplicitNewTask(t *testing.T) {
	f := newRouteActionsTestFixture(t)
	ctx := context.Background()
	prior := f.receive(t, "terminal-followup-negative-prior", "Keep this task active.", app.ConversationRoutingInput{})
	priorSnapshot, err := f.store.LoadConversationRouteSnapshot(ctx, prior)
	if err != nil {
		t.Fatal(err)
	}
	priorSnapshot.Context.ModelID = prior.Input.ModelID
	if err := f.store.ApplyConversationRoute(ctx, prior, priorSnapshot,
		app.ConversationRouteDecision{Action: app.ConversationRouteNew, ExplicitNew: true}); err != nil {
		t.Fatal(err)
	}
	var priorTaskID string
	if err := f.store.pool.QueryRow(ctx, `SELECT task_id FROM conversation_messages WHERE id=$1`, prior.Message.ID).Scan(&priorTaskID); err != nil {
		t.Fatal(err)
	}

	activeFollowup := f.receive(t, "terminal-followup-negative-active", "A separate new request while the prior Task is active.",
		app.ConversationRoutingInput{PreviousClientMessageID: "terminal-followup-negative-prior"})
	activeSnapshot, err := f.store.LoadConversationRouteSnapshot(ctx, activeFollowup)
	if err != nil {
		t.Fatal(err)
	}
	activeSnapshot.Context.ModelID = activeFollowup.Input.ModelID
	if err := f.store.ApplyConversationRoute(ctx, activeFollowup, activeSnapshot,
		app.ConversationRouteDecision{Action: app.ConversationRouteNew, ExplicitNew: true}); err != nil {
		t.Fatal(err)
	}
	var activeTaskID string
	if err := f.store.pool.QueryRow(ctx, `SELECT task_id FROM conversation_messages WHERE id=$1`, activeFollowup.Message.ID).Scan(&activeTaskID); err != nil {
		t.Fatal(err)
	}
	if activeTaskID == priorTaskID {
		t.Fatalf("independent new request reused active Task %q", priorTaskID)
	}

	if _, err := f.store.pool.Exec(ctx, `UPDATE tasks SET status='completed',finished_at=clock_timestamp(),
lease_owner='',lease_expires_at=NULL WHERE id=$1`, activeTaskID); err != nil {
		t.Fatal(err)
	}
	nonExplicit := f.receive(t, "terminal-followup-negative-nonexplicit", "Another request with no explicit follow-up marker.",
		app.ConversationRoutingInput{PreviousClientMessageID: "terminal-followup-negative-active"})
	nonExplicitSnapshot, err := f.store.LoadConversationRouteSnapshot(ctx, nonExplicit)
	if err != nil {
		t.Fatal(err)
	}
	nonExplicitSnapshot.Context.ModelID = nonExplicit.Input.ModelID
	if err := f.store.ApplyConversationRoute(ctx, nonExplicit, nonExplicitSnapshot,
		app.ConversationRouteDecision{Action: app.ConversationRouteNew}); err != nil {
		t.Fatal(err)
	}
	var relationCount int
	if err := f.store.pool.QueryRow(ctx, `SELECT count(*) FROM task_followup_links`).Scan(&relationCount); err != nil {
		t.Fatal(err)
	}
	if relationCount != 0 {
		t.Fatalf("active or non-explicit new Task created %d follow-up links", relationCount)
	}
}
