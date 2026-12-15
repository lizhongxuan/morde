package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	identitydomain "morde/server/internal/domain/identity"
)

func TestMainAgentFailedHandoffRetryRecoversSameTask(t *testing.T) {
	f := newRouteActionsTestFixture(t)
	ctx := context.Background()
	claim := f.receiveMainAgent(t, "handoff-create-turn-001", "create a tracked task", app.ConversationRoutingInput{})
	if !claim.MainAgentToolsEnabled {
		t.Fatal("new main-Agent Turn did not enable the tool contract")
	}
	identity := app.ConversationMainAgentIdentityForClaim(claim)
	initialSnapshot, err := f.store.LoadConversationRouteSnapshot(ctx, claim)
	if err != nil {
		t.Fatal(err)
	}
	initialSnapshot.Context.ModelID = claim.Input.ModelID
	initialRequest, err := app.ConversationRouteMainAgentToolModelRequest(initialSnapshot.Context)
	if err != nil {
		t.Fatal(err)
	}
	inputService, err := app.NewConversationMainAgentCheckpointService(f.store, f.store.operationResultSealer.Load())
	if err != nil {
		t.Fatal(err)
	}
	initialEnvelope, err := json.Marshal(map[string]string{"route_policy": initialRequest.Instructions, "authorized_route_context": initialRequest.Input[0].Text})
	if err != nil {
		t.Fatal(err)
	}
	boundEnvelope, err := inputService.BindTurnInput(ctx, claim, identity, initialEnvelope)
	if err != nil || string(boundEnvelope) != string(initialEnvelope) {
		t.Fatalf("bind initial Turn input: %v", err)
	}
	candidates, err := f.store.CaptureConversationTaskCandidateSnapshot(ctx, claim)
	if err != nil || candidates.SnapshotID == "" || len(candidates.Candidates) != 0 {
		t.Fatalf("capture candidates = %+v, %v", candidates, err)
	}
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
	createTool, err := app.NewMainConversationCreateTask(f.store)
	if err != nil {
		t.Fatal(err)
	}
	broker, err := app.NewMainConversationToolBroker(f.store, f.store.operationResultSealer.Load(),
		&handoffCandidateFixtureTool{snapshotID: candidates.SnapshotID}, createTool)
	if err != nil {
		t.Fatal(err)
	}
	candidateCall := app.ModelToolCall{CallID: "candidate-call-001", Name: app.CloudDSHMainConversationTasksToolName, Arguments: `{}`}
	issue("candidate-model-001", 1, candidateCall)
	if result, err := broker.Execute(ctx, app.MainConversationToolCall{Claim: claim, Identity: identity,
		ThroughSequence: 1, ModelCallID: "candidate-model-001", Call: candidateCall}); err != nil || result.Status != app.AgentToolSucceeded {
		t.Fatalf("candidate tool = %+v, %v", result, err)
	}
	checkpointResult(candidateCall.CallID, 2, "14")
	createCall := app.ModelToolCall{CallID: "create-call-001", Name: app.MainConversationCreateTaskToolName,
		Arguments: fmt.Sprintf(`{"snapshot_id":%q,"candidate_call_id":%q,"title":"Synthetic work","objective":"Complete the isolated work","done_when":"The evidence is available"}`,
			candidates.SnapshotID, candidateCall.CallID)}
	issue("create-model-001", 2, createCall)
	digest, err := app.MainConversationToolRequestDigest(createCall)
	if err != nil {
		t.Fatal(err)
	}
	issued := app.MainConversationToolCall{Claim: claim, Identity: identity, ThroughSequence: 2,
		ModelCallID: "create-model-001", Call: createCall, RequestDigest: digest}
	if _, err := f.store.PrepareMainConversationToolCall(ctx, issued); err != nil {
		t.Fatal(err)
	}
	if err := f.store.BeginMainConversationToolCall(ctx, issued); err != nil {
		t.Fatal(err)
	}
	command, err := app.ParseMainConversationCreateTaskCommand(claim, createCall)
	if err != nil {
		t.Fatal(err)
	}
	type createResult struct {
		value app.ConversationTaskHandoffResult
		err   error
	}
	start := make(chan struct{})
	results := make(chan createResult, 2)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			value, err := f.store.CreateConversationTaskHandoff(ctx, command)
			results <- createResult{value: value, err: err}
		}()
	}
	close(start)
	wg.Wait()
	close(results)
	var created app.ConversationTaskHandoffResult
	for got := range results {
		if got.err != nil || !domain.ValidTaskID(got.value.TaskID) || got.value.Status != "waiting" ||
			(created.TaskID != "" && created.TaskID != got.value.TaskID) {
			t.Fatalf("concurrent create returned inconsistent handoff: first=%+v, next=%+v, err=%v", created, got.value, got.err)
		}
		created = got.value
	}
	if _, found, err := f.store.ClaimNextTask(ctx, "premature-task-worker", time.Minute); err != nil || found {
		t.Fatalf("unsettled handoff was claimed: found=%t err=%v", found, err)
	}
	// Fail after the internal Task committed but before the broker settled it.
	// The same call is recoverable, whereas an uncertain external call blocks.
	principal := identitydomain.Principal{UserID: f.ownerID, Kind: identitydomain.KindSession, TokenID: f.authorization.TokenID}
	if err := f.store.FailConversationRoute(ctx, claim, "model_unavailable"); err != nil {
		t.Fatal(err)
	}
	eligibility, err := f.store.GetConversationMessageRetryEligibility(ctx, principal, "", f.conversation.ID, claim.Message.ID, f.instanceID)
	if err != nil || !eligibility.Eligible {
		t.Fatalf("committed internal handoff should be recoverable: %+v %v", eligibility, err)
	}
	unknownCall := app.ModelToolCall{CallID: "unknown-external-001", Name: "morde_web_search", Arguments: `{"query":"public source"}`}
	issue("unknown-external-model-001", 3, unknownCall)
	unknownDigest, err := app.MainConversationToolRequestDigest(unknownCall)
	if err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO conversation_main_agent_tool_calls
(message_id,service_instance_id,owner_id,actor_id,conversation_id,session_id,checkpoint_through_sequence,authorization_version,
 call_id,model_call_id,tool_name,request_digest,state,dispatch_lease_owner,dispatch_lease_version)
VALUES ($1,$2::uuid,$3,$3,$4,$5,2,1,$6,$7,$8,$9,'unknown',$10,$11)`,
		claim.Message.ID, f.instanceID, f.ownerID, f.conversation.ID, identity.SessionID, unknownCall.CallID,
		"unknown-external-model-001", unknownCall.Name, unknownDigest, claim.LeaseOwner, claim.LeaseVersion)
	eligibility, err = f.store.GetConversationMessageRetryEligibility(ctx, principal, "", f.conversation.ID, claim.Message.ID, f.instanceID)
	if err != nil || eligibility.Eligible || eligibility.Reason != app.ConversationMessageRetryReasonReconciliationRequired {
		t.Fatalf("unknown external call should block retry: %+v %v", eligibility, err)
	}
	if err := f.store.RetryConversationRoute(ctx, principal, "", f.conversation.ID, claim.Message.ID, f.instanceID, "handoff-retry-blocked-001"); err == nil {
		t.Fatal("unknown external call did not block write retry")
	}
	exec(`UPDATE conversation_main_agent_tool_calls SET state='settled',response_ciphertext=decode('01','hex'),
response_digest=decode(repeat('20',32),'hex'),rendered_result_digest=decode(repeat('21',32),'hex')
WHERE message_id=$1 AND session_id=$2 AND call_id=$3`, claim.Message.ID, identity.SessionID, unknownCall.CallID)
	if err := f.store.RetryConversationRoute(ctx, principal, "", f.conversation.ID, claim.Message.ID, f.instanceID, "handoff-retry-after-reconcile-001"); err != nil {
		t.Fatalf("retry committed internal handoff: %v", err)
	}
	restarted, found, err := f.store.ClaimConversationRoute(ctx, "retry-handoff-worker", time.Minute)
	if err != nil || !found || restarted.Message.ID != claim.Message.ID || restarted.RouteAttempt != claim.RouteAttempt+1 ||
		!restarted.MainAgentToolsEnabled || restarted.Authorization.Version != claim.Authorization.Version || restarted.Authorization.TokenID != claim.Authorization.TokenID {
		t.Fatalf("retry claim changed its durable contract: found=%t claim=%+v err=%v", found, restarted, err)
	}
	var closed bool
	if err := f.store.pool.QueryRow(ctx, `SELECT main_agent_dispatch_closed FROM conversation_message_routes WHERE message_id=$1`, claim.Message.ID).Scan(&closed); err != nil || !closed {
		t.Fatalf("retry opened handoff fence: closed=%v err=%v", closed, err)
	}
	retrySnapshot, err := f.store.LoadConversationRouteSnapshot(ctx, restarted)
	if err != nil {
		t.Fatal(err)
	}
	retrySnapshot.Context.ModelID = restarted.Input.ModelID
	retrySnapshot.Context.History = nil
	retrySnapshot.Context.HistoryIncomplete = false
	retrySnapshot.Context.CompactMainAgentPriorRequestPreviews = true
	retryRequest, err := app.ConversationRouteMainAgentToolModelRequest(retrySnapshot.Context)
	if err != nil {
		t.Fatal(err)
	}
	retryEnvelope, err := json.Marshal(map[string]string{"route_policy": retryRequest.Instructions, "authorized_route_context": retryRequest.Input[0].Text})
	if err != nil {
		t.Fatal(err)
	}
	boundEnvelope, err = inputService.BindTurnInput(ctx, restarted, identity, retryEnvelope)
	if err != nil || string(boundEnvelope) != string(initialEnvelope) {
		t.Fatalf("retry lost its original DSH input: %v", err)
	}
	recovered, err := broker.Execute(ctx, app.MainConversationToolCall{Claim: restarted, Identity: identity,
		ThroughSequence: 2, ModelCallID: "create-model-001", Call: createCall})
	if err != nil || recovered.Status != app.AgentToolSucceeded {
		t.Fatalf("recover handoff through broker = %+v, %v", recovered, err)
	}
	var recoveredResult app.ConversationTaskHandoffResult
	if err := json.Unmarshal([]byte(recovered.Output), &recoveredResult); err != nil || recoveredResult.TaskID != created.TaskID {
		t.Fatalf("recovered different Task: %+v, %v", recoveredResult, err)
	}
	var taskCount, handoffCount int
	if err := f.store.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM tasks WHERE conversation_id=$1),
(SELECT count(*) FROM conversation_task_handoffs WHERE message_id=$2)`, f.conversation.ID, claim.Message.ID).
		Scan(&taskCount, &handoffCount); err != nil || taskCount != 1 || handoffCount != 1 {
		t.Fatalf("duplicate work: tasks=%d handoffs=%d err=%v", taskCount, handoffCount, err)
	}
	changed := createCall
	changed.Arguments = fmt.Sprintf(`{"snapshot_id":%q,"candidate_call_id":%q,"title":"Synthetic work","objective":"Different work","done_when":"The evidence is available"}`,
		candidates.SnapshotID, candidateCall.CallID)
	changedCommand, err := app.ParseMainConversationCreateTaskCommand(restarted, changed)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.store.RecoverConversationTaskHandoff(ctx, changedCommand); domain.CodeOf(err) != domain.CodeIdempotencyConflict {
		t.Fatalf("same call with changed arguments was accepted: %v", err)
	}
	checkpointResult(createCall.CallID, 3, "15")
	snapshot, err := f.store.LoadConversationRouteSnapshot(ctx, restarted)
	if err != nil {
		t.Fatal(err)
	}
	snapshot.Context.ModelID = restarted.Input.ModelID
	if err := f.store.ApplyConversationRoute(ctx, restarted, snapshot,
		app.ConversationRouteDecision{Action: app.ConversationRouteReply, Reply: "已创建任务，正在准备交接。"}); err != nil {
		t.Fatalf("publish original Turn handoff: %v", err)
	}
	claimed, found, err := f.store.ClaimNextTask(ctx, "handed-off-task-worker", time.Minute)
	if err != nil || !found || claimed.ID != created.TaskID {
		t.Fatalf("claim reconciled handoff: id=%s found=%t err=%v", claimed.ID, found, err)
	}
}
