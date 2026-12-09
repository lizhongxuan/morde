package postgres

import (
	"context"
	"sync"
	"testing"
	"time"

	"morde/server/internal/app"
)

// This exercises the real Task claim query against persisted handoff facts.
// Parsing and authenticating checkpoint events is tested at the checkpoint
// boundary; here mismatched or absent evidence must never release a Task.
func TestConversationTaskHandoffClaimWaitsForExactEvidenceAndUnknownOperations(t *testing.T) {
	f := newRouteActionsTestFixture(t)
	ctx := context.Background()
	legacy := f.receive(t, "handoff-task-source-001", "prepare an isolated task", app.ConversationRoutingInput{})
	snapshot, err := f.store.LoadConversationRouteSnapshot(ctx, legacy)
	if err != nil {
		t.Fatal(err)
	}
	snapshot.Context.ModelID = legacy.Input.ModelID
	if err := f.store.ApplyConversationRoute(ctx, legacy, snapshot, app.ConversationRouteDecision{Action: app.ConversationRouteNew}); err != nil {
		t.Fatal(err)
	}
	var taskID string
	if err := f.store.pool.QueryRow(ctx, `SELECT task_id FROM conversation_messages WHERE id=$1`, legacy.Message.ID).Scan(&taskID); err != nil {
		t.Fatal(err)
	}
	claim := f.receiveMainAgent(t, "handoff-turn-source-001", "hand the work over", app.ConversationRoutingInput{})
	identity := app.ConversationMainAgentIdentityForClaim(claim)
	modelCallID, createCallID, otherCallID := "model-handoff-001", "create-handoff-001", "other-handoff-001"
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := f.store.pool.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO model_call_ledger(owner_id,source,call_id,request_digest,model_id,provider_model,reserved_tokens,state)
VALUES ($1,'route',$2,decode(repeat('01',32),'hex'),'p1234567','test',10,'dispatched')`, f.ownerID, modelCallID)
	exec(`INSERT INTO conversation_main_agent_model_calls
(message_id,service_instance_id,owner_id,actor_id,conversation_id,session_id,through_sequence,authorization_version,
 call_id,request_digest,model_id,model_version,state,dispatch_lease_owner,dispatch_lease_version,response_ciphertext,response_digest)
VALUES ($1,$2::uuid,$3,$3,$4,$5,1,1,$6,decode(repeat('01',32),'hex'),'p1234567',clock_timestamp(),
 'settled','model-worker',1,decode('01','hex'),decode(repeat('02',32),'hex'))`,
		claim.Message.ID, f.instanceID, f.ownerID, f.conversation.ID, identity.SessionID, modelCallID)
	insertTool := func(callID, name string) {
		t.Helper()
		exec(`INSERT INTO conversation_main_agent_issued_tool_calls(message_id,session_id,actor_id,call_id,model_call_id,tool_name,request_digest)
VALUES ($1,$2,$3,$4,$5,$6,decode(repeat('03',32),'hex'))`, claim.Message.ID, identity.SessionID, f.ownerID, callID, modelCallID, name)
		exec(`INSERT INTO conversation_main_agent_tool_calls
(message_id,service_instance_id,owner_id,actor_id,conversation_id,session_id,checkpoint_through_sequence,
 authorization_version,call_id,model_call_id,tool_name,request_digest,state,dispatch_lease_owner,dispatch_lease_version)
VALUES ($1,$2::uuid,$3,$3,$4,$5,1,1,$6,$7,$8,decode(repeat('03',32),'hex'),'dispatched','tool-worker',1)`,
			claim.Message.ID, f.instanceID, f.ownerID, f.conversation.ID, identity.SessionID, callID, modelCallID, name)
	}
	insertTool(createCallID, "create_task")
	candidates, err := f.store.CaptureConversationTaskCandidateSnapshot(ctx, claim)
	if err != nil || candidates.SnapshotID == "" {
		t.Fatalf("capture handoff candidates: %+v, %v", candidates, err)
	}
	exec(`INSERT INTO conversation_task_handoffs
(message_id,owner_id,actor_id,conversation_id,session_id,call_id,task_id,candidate_snapshot_id,candidate_snapshot_digest,
 task_revision,authorization_version,checkpoint_through_sequence)
SELECT $1,$2,$2,$3,$4,$5,$6,snapshot_id,candidate_digest,0,1,1
FROM conversation_task_candidate_snapshots WHERE snapshot_id=$7`,
		claim.Message.ID, f.ownerID, f.conversation.ID, identity.SessionID, createCallID, taskID, candidates.SnapshotID)
	assertWaiting := func(stage string) {
		t.Helper()
		_, found, err := f.store.ClaimNextTask(ctx, "handoff-probe", time.Minute)
		if err != nil || found {
			t.Fatalf("%s: found=%t, err=%v; handoff must remain queued", stage, found, err)
		}
	}
	assertWaiting("unclosed dispatch")
	exec(`UPDATE conversation_message_routes SET main_agent_dispatch_closed=true WHERE message_id=$1`, claim.Message.ID)
	assertWaiting("unsettled create call")
	exec(`UPDATE conversation_main_agent_tool_calls SET state='settled',response_ciphertext=decode('01','hex'),
response_digest=decode(repeat('05',32),'hex'),rendered_result_digest=decode(repeat('06',32),'hex')
WHERE message_id=$1 AND session_id=$2 AND call_id=$3`, claim.Message.ID, identity.SessionID, createCallID)
	assertWaiting("missing result checkpoint")
	exec(`INSERT INTO conversation_main_agent_checkpoint_heads
(service_instance_id,owner_id,actor_id,conversation_id,session_id,agent_id,generation,through_sequence,digest)
VALUES ($1::uuid,$2,$2,$3,$4,$5,$6,3,decode(repeat('07',32),'hex'))`,
		f.instanceID, f.ownerID, f.conversation.ID, identity.SessionID, identity.AgentID, identity.Generation)
	exec(`INSERT INTO conversation_main_agent_checkpoint_pages
(service_instance_id,owner_id,actor_id,conversation_id,session_id,from_sequence,through_sequence,digest,ciphertext)
VALUES ($1::uuid,$2,$2,$3,$4,2,3,decode(repeat('07',32),'hex'),decode('01','hex'))`,
		f.instanceID, f.ownerID, f.conversation.ID, identity.SessionID)
	exec(`INSERT INTO conversation_main_agent_tool_checkpoint_results
(message_id,session_id,call_id,result_event_sequence,checkpoint_digest,rendered_result_digest)
VALUES ($1,$2,$3,2,decode(repeat('07',32),'hex'),decode(repeat('08',32),'hex'))`, claim.Message.ID, identity.SessionID, createCallID)
	assertWaiting("checkpoint with a different result")
	exec(`UPDATE conversation_main_agent_tool_checkpoint_results SET rendered_result_digest=decode(repeat('06',32),'hex')
WHERE message_id=$1 AND session_id=$2 AND call_id=$3`, claim.Message.ID, identity.SessionID, createCallID)
	exec(`UPDATE conversation_main_agent_tool_checkpoint_results SET checkpoint_digest=decode(repeat('0b',32),'hex')
WHERE message_id=$1 AND session_id=$2 AND call_id=$3`, claim.Message.ID, identity.SessionID, createCallID)
	assertWaiting("result refers to a different checkpoint page")
	exec(`UPDATE conversation_main_agent_tool_checkpoint_results SET checkpoint_digest=decode(repeat('07',32),'hex'),result_event_sequence=1
WHERE message_id=$1 AND session_id=$2 AND call_id=$3`, claim.Message.ID, identity.SessionID, createCallID)
	assertWaiting("result predates dispatch")
	exec(`UPDATE conversation_main_agent_tool_checkpoint_results SET result_event_sequence=2
WHERE message_id=$1 AND session_id=$2 AND call_id=$3`, claim.Message.ID, identity.SessionID, createCallID)
	insertTool(otherCallID, "morde_web_search")
	assertWaiting("other operation still dispatched")
	exec(`UPDATE conversation_main_agent_tool_calls SET state='unknown' WHERE message_id=$1 AND session_id=$2 AND call_id=$3`,
		claim.Message.ID, identity.SessionID, otherCallID)
	assertWaiting("other operation has unknown outcome")
	exec(`UPDATE conversation_main_agent_tool_calls SET state='settled',response_ciphertext=decode('01','hex'),
response_digest=decode(repeat('09',32),'hex'),rendered_result_digest=decode(repeat('0a',32),'hex')
WHERE message_id=$1 AND session_id=$2 AND call_id=$3`, claim.Message.ID, identity.SessionID, otherCallID)
	assertWaiting("original Turn has not published its handoff")
	exec(`UPDATE conversation_messages SET task_id=$2,delivery_status='applied' WHERE id=$1`, claim.Message.ID, taskID)
	exec(`UPDATE conversation_message_routes SET state='routed',lease_owner='',lease_expires_at=NULL WHERE message_id=$1`, claim.Message.ID)
	exec(`UPDATE conversation_message_routes SET main_agent_dispatch_closed=false WHERE message_id=$1`, claim.Message.ID)
	assertWaiting("dispatch fence is not closed")
	exec(`UPDATE conversation_message_routes SET main_agent_dispatch_closed=true WHERE message_id=$1`, claim.Message.ID)

	var wg sync.WaitGroup
	start := make(chan struct{})
	type result struct {
		id    string
		found bool
		err   error
	}
	results := make(chan result, 2)
	for _, worker := range []string{"handoff-worker-a", "handoff-worker-b"} {
		wg.Add(1)
		go func(worker string) {
			defer wg.Done()
			<-start
			value, found, err := f.store.ClaimNextTask(ctx, worker, time.Minute)
			results <- result{id: value.ID, found: found, err: err}
		}(worker)
	}
	close(start)
	wg.Wait()
	close(results)
	claimed := 0
	for got := range results {
		if got.err != nil {
			t.Fatal(got.err)
		}
		if got.found {
			claimed++
			if got.id != taskID {
				t.Fatalf("claimed unexpected Task %s", got.id)
			}
		}
	}
	if claimed != 1 {
		t.Fatalf("successful claims = %d, want 1", claimed)
	}
}
