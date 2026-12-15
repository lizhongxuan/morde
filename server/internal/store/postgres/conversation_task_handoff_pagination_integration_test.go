package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"morde/server/internal/app"
	"morde/server/internal/domain"
)

// This exercises the real Task reader, broker, paging store and creation
// transaction. Checkpoint rows model verified DSH tool/result events; the
// checkpoint parser itself is covered by the main-Agent checkpoint tests.
func TestConversationTaskHandoffPagesAllCandidatesBeforeCreate(t *testing.T) {
	f := newRouteActionsTestFixture(t)
	ctx := context.Background()
	claim := f.receiveMainAgent(t, "handoff-pagination-001", "create independent work", app.ConversationRoutingInput{})
	creator := resultAggregationFixture{store: f.store, ownerID: f.ownerID, conversation: f.conversation}
	for i := 0; i < maxConversationTaskHandoffCandidates+1; i++ {
		creator.createTask(t, f.ownerID, fmt.Sprintf("existing work %d", i))
	}
	identity := app.ConversationMainAgentIdentityForClaim(claim)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := f.store.pool.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO conversation_main_agent_checkpoint_heads
(service_instance_id,owner_id,actor_id,conversation_id,session_id,agent_id,generation,through_sequence,digest)
VALUES ($1::uuid,$2,$2,$3,$4,$5,$6,1,decode(repeat('11',32),'hex'))`,
		f.instanceID, f.ownerID, f.conversation.ID, identity.SessionID, identity.AgentID, identity.Generation)
	exec(`INSERT INTO conversation_main_agent_checkpoint_pages
(service_instance_id,owner_id,actor_id,conversation_id,session_id,from_sequence,through_sequence,digest,ciphertext)
VALUES ($1::uuid,$2,$2,$3,$4,0,1,decode(repeat('11',32),'hex'),decode('01','hex'))`,
		f.instanceID, f.ownerID, f.conversation.ID, identity.SessionID)
	issue := func(modelID string, through int64, call app.ModelToolCall) {
		t.Helper()
		digest, err := app.MainConversationToolRequestDigest(call)
		if err != nil {
			t.Fatal(err)
		}
		exec(`INSERT INTO model_call_ledger(owner_id,source,call_id,request_digest,model_id,provider_model,reserved_tokens,state,input_tokens,output_tokens,settled_at)
VALUES ($1,'route',$2,decode(repeat('12',32),'hex'),'p1234567','test',10,'settled',1,1,clock_timestamp())`, f.ownerID, modelID)
		exec(`INSERT INTO conversation_main_agent_model_calls
(message_id,service_instance_id,owner_id,actor_id,conversation_id,session_id,through_sequence,authorization_version,
 call_id,request_digest,model_id,model_version,state,dispatch_lease_owner,dispatch_lease_version,response_ciphertext,response_digest)
VALUES ($1,$2::uuid,$3,$3,$4,$5,$6,1,$7,decode(repeat('12',32),'hex'),'p1234567',clock_timestamp(),
 'settled','model-worker',1,decode('01','hex'),decode(repeat('13',32),'hex'))`,
			claim.Message.ID, f.instanceID, f.ownerID, f.conversation.ID, identity.SessionID, through, modelID)
		exec(`INSERT INTO conversation_main_agent_issued_tool_calls(message_id,session_id,actor_id,call_id,model_call_id,tool_name,request_digest)
VALUES ($1,$2,$3,$4,$5,$6,$7)`, claim.Message.ID, identity.SessionID, f.ownerID, call.CallID, modelID, call.Name, digest)
	}
	checkpointResult := func(callID string, seq int64, digestByte string) {
		t.Helper()
		exec(`INSERT INTO conversation_main_agent_checkpoint_pages
(service_instance_id,owner_id,actor_id,conversation_id,session_id,from_sequence,through_sequence,digest,ciphertext)
VALUES ($1::uuid,$2,$2,$3,$4,$5,$5,decode(repeat($6,32),'hex'),decode('01','hex'))`,
			f.instanceID, f.ownerID, f.conversation.ID, identity.SessionID, seq, digestByte)
		exec(`UPDATE conversation_main_agent_checkpoint_heads SET through_sequence=$6,digest=decode(repeat($7,32),'hex')
WHERE service_instance_id=$1::uuid AND owner_id=$2 AND actor_id=$2 AND conversation_id=$3 AND session_id=$4 AND agent_id=$5`,
			f.instanceID, f.ownerID, f.conversation.ID, identity.SessionID, identity.AgentID, seq, digestByte)
		exec(`INSERT INTO conversation_main_agent_tool_checkpoint_results
(message_id,session_id,call_id,result_event_sequence,checkpoint_digest,rendered_result_digest)
SELECT message_id,session_id,call_id,$4,decode(repeat($5,32),'hex'),rendered_result_digest
FROM conversation_main_agent_tool_calls WHERE message_id=$1 AND session_id=$2 AND call_id=$3 AND state='settled'`,
			claim.Message.ID, identity.SessionID, callID, seq, digestByte)
	}
	authorization := projectConversationTestAuthorization{}
	tasks, err := app.NewTaskService(f.store, authorization, authorization)
	if err != nil {
		t.Fatal(err)
	}
	candidates, err := app.NewCloudDSHMainConversationTasks(tasks, f.store, f.store, f.store.operationResultSealer.Load())
	if err != nil {
		t.Fatal(err)
	}
	create, err := app.NewMainConversationCreateTask(f.store)
	if err != nil {
		t.Fatal(err)
	}
	broker, err := app.NewMainConversationToolBroker(f.store, f.store.operationResultSealer.Load(), candidates, create)
	if err != nil {
		t.Fatal(err)
	}
	call := func(modelID string, through int64, value app.ModelToolCall) app.AgentToolResult {
		t.Helper()
		issue(modelID, through, value)
		result, err := broker.Execute(ctx, app.MainConversationToolCall{Claim: claim, Identity: identity,
			ThroughSequence: through, ModelCallID: modelID, Call: value})
		if err != nil || result.Status != app.AgentToolSucceeded {
			t.Fatalf("tool %s failed: %+v, %v", value.Name, result, err)
		}
		return result
	}
	type page struct {
		SnapshotID string `json:"snapshot_id"`
		NextCursor string `json:"next_cursor"`
		Incomplete bool   `json:"incomplete"`
		Candidates []struct {
			TaskID string `json:"task_id"`
		} `json:"candidates"`
	}
	firstCall := app.ModelToolCall{CallID: "candidate-page-001", Name: app.CloudDSHMainConversationTasksToolName,
		Arguments: `{"action":"candidates"}`}
	firstResult := call("candidate-page-model-001", 1, firstCall)
	var first page
	if err := json.Unmarshal([]byte(firstResult.Output), &first); err != nil || !first.Incomplete || first.NextCursor == "" ||
		first.SnapshotID != "" || len(first.Candidates) != maxConversationTaskHandoffCandidates {
		t.Fatalf("first candidate page = %+v, %v", first, err)
	}
	checkpointResult(firstCall.CallID, 2, "14")
	arguments, err := json.Marshal(map[string]string{"action": "candidates", "cursor": first.NextCursor})
	if err != nil {
		t.Fatal(err)
	}
	lastCall := app.ModelToolCall{CallID: "candidate-page-002", Name: app.CloudDSHMainConversationTasksToolName, Arguments: string(arguments)}
	lastResult := call("candidate-page-model-002", 2, lastCall)
	var last page
	if err := json.Unmarshal([]byte(lastResult.Output), &last); err != nil || last.Incomplete || last.NextCursor != "" ||
		last.SnapshotID == "" || len(last.Candidates) != 1 {
		t.Fatalf("last candidate page = %+v, %v", last, err)
	}
	checkpointResult(lastCall.CallID, 3, "15")
	createArguments, err := json.Marshal(map[string]any{"snapshot_id": last.SnapshotID, "candidate_call_id": lastCall.CallID,
		"title": "Independent work", "objective": "Finish the separate work", "done_when": "Evidence is available",
		"dependency_task_ids": []string{last.Candidates[0].TaskID}})
	if err != nil {
		t.Fatal(err)
	}
	createCall := app.ModelToolCall{CallID: "page-create-001", Name: app.MainConversationCreateTaskToolName, Arguments: string(createArguments)}
	createdResult := call("page-create-model-001", 3, createCall)
	var created app.ConversationTaskHandoffResult
	if err := json.Unmarshal([]byte(createdResult.Output), &created); err != nil || !domain.ValidTaskID(created.TaskID) || created.Status != "waiting" {
		t.Fatalf("paged Task creation = %+v, %v", created, err)
	}
	var dependencyCount int
	if err := f.store.pool.QueryRow(ctx, `SELECT count(*) FROM task_dependencies WHERE task_id=$1 AND dependency_task_id=$2`,
		created.TaskID, last.Candidates[0].TaskID).Scan(&dependencyCount); err != nil || dependencyCount != 1 {
		t.Fatalf("dependency from final page was not saved: count=%d, err=%v", dependencyCount, err)
	}
}
