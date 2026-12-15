package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
)

type handoffCandidateFixtureTool struct{ snapshotID string }

func (tool *handoffCandidateFixtureTool) Definition() app.AgentToolDefinition {
	return app.AgentToolDefinition{ModelTool: app.ModelTool{Name: app.CloudDSHMainConversationTasksToolName,
		Parameters: json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`)}}
}

func (tool *handoffCandidateFixtureTool) Execute(_ context.Context, _ app.ConversationRouteClaim, call app.ModelToolCall) (app.AgentToolResult, error) {
	return app.AgentToolResult{Status: app.AgentToolSucceeded, Output: fmt.Sprintf(
		`{"status":"ok","tool_call_id":%q,"selection_required":true,"candidates":[],"incomplete":false,"snapshot_id":%q}`, call.CallID, tool.snapshotID)}, nil
}

// The checkpoint rows below model already-verified tool/result observations.
// The checkpoint parser's separate tests verify how those observations are
// derived from DSH events; this test exercises the real broker and Task store.
func TestConversationTaskHandoffCreatesAtomicallyAndRecoversAfterCommit(t *testing.T) {
	f := newRouteActionsTestFixture(t)
	ctx := context.Background()
	claim := f.receiveMainAgent(t, "handoff-create-turn-001", "create a tracked task", app.ConversationRoutingInput{})
	if !claim.MainAgentToolsEnabled {
		t.Fatal("new main-Agent Turn did not enable the tool contract")
	}
	modelSnapshot, err := f.store.LoadConversationRouteSnapshot(ctx, claim)
	if err != nil {
		t.Fatal(err)
	}
	modelSnapshot.Context.ModelID = claim.Input.ModelID
	identity := app.ConversationMainAgentIdentityForClaim(claim)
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
	// The model must be able to continue the same authorized Turn after its
	// own handoff without treating that Task as a concurrent context change.
	fence := app.ConversationRouteModelFence{Claim: claim, Context: modelSnapshot.Context}
	if err := f.store.WithTx(ctx, func(tx pgx.Tx) error {
		return checkConversationRouteModelFence(ctx, tx, fence, claim.Input.ModelID, f.store.operationResultSealer.Load())
	}); err != nil {
		t.Fatalf("model cannot continue after its own Task handoff: %v", err)
	}
	rollback := errors.New("rollback temporary token revocation")
	if err := f.store.WithTx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE tokens SET revoked_at=clock_timestamp() WHERE id=$1`, claim.Authorization.TokenID); err != nil {
			return err
		}
		if err := checkConversationRouteModelFence(ctx, tx, fence, claim.Input.ModelID, f.store.operationResultSealer.Load()); domain.CodeOf(err) != domain.CodeUnauthenticated {
			t.Errorf("model fence accepted revoked authorization: %v", err)
		}
		return rollback
	}); !errors.Is(err, rollback) {
		t.Fatalf("rollback temporary token revocation: %v", err)
	}
	if err := f.store.ApplyConversationRoute(ctx, claim, modelSnapshot,
		app.ConversationRouteDecision{Action: app.ConversationRouteClarify, Question: "要改哪个任务？"}); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("committed Task handoff allowed a different final route action: %v", err)
	}
	if _, found, err := f.store.ClaimNextTask(ctx, "premature-task-worker", time.Minute); err != nil || found {
		t.Fatalf("unsettled handoff was claimed: found=%t err=%v", found, err)
	}
	// Simulate a crash after the transaction committed, before the broker wrote
	// its tool result. A new route lease must recover the same Task by call ID.
	exec(`UPDATE conversation_message_routes SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE message_id=$1`, claim.Message.ID)
	exec(`UPDATE conversation_main_agent_session_leases SET lease_expires_at=clock_timestamp()-interval '1 second'
WHERE service_instance_id=$1::uuid AND owner_id=$2 AND actor_id=$2 AND conversation_id=$3`, f.instanceID, f.ownerID, f.conversation.ID)
	restarted, found, err := f.store.ClaimConversationRoute(ctx, "restart-handoff-worker", time.Minute)
	if err != nil || !found || restarted.Message.ID != claim.Message.ID {
		t.Fatalf("reclaim Turn: found=%t, claim=%+v, err=%v", found, restarted, err)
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

	// A later Turn can inspect that running Task and still create a distinct
	// piece of work. Similar topics are candidates, not automatic duplicates.
	claim = f.receiveMainAgent(t, "handoff-create-independent-002", "create another independent task", app.ConversationRoutingInput{})
	identity = app.ConversationMainAgentIdentityForClaim(claim)
	authorization := projectConversationTestAuthorization{}
	tasks, err := app.NewTaskService(f.store, authorization, authorization)
	if err != nil {
		t.Fatal(err)
	}
	actualCandidates, err := app.NewCloudDSHMainConversationTasks(tasks, f.store, f.store, f.store.operationResultSealer.Load())
	if err != nil {
		t.Fatal(err)
	}
	independentBroker, err := app.NewMainConversationToolBroker(f.store, f.store.operationResultSealer.Load(), actualCandidates, createTool)
	if err != nil {
		t.Fatal(err)
	}
	checkCall := app.ModelToolCall{CallID: "independent-candidate-002", Name: app.CloudDSHMainConversationTasksToolName,
		Arguments: `{"action":"candidates"}`}
	issue("independent-candidate-model-002", 3, checkCall)
	checked, err := independentBroker.Execute(ctx, app.MainConversationToolCall{Claim: claim, Identity: identity,
		ThroughSequence: 3, ModelCallID: "independent-candidate-model-002", Call: checkCall})
	var candidateResult struct {
		SnapshotID string `json:"snapshot_id"`
		Candidates []struct {
			TaskID string `json:"task_id"`
		} `json:"candidates"`
	}
	if err != nil || checked.Status != app.AgentToolSucceeded || json.Unmarshal([]byte(checked.Output), &candidateResult) != nil ||
		candidateResult.SnapshotID == "" || len(candidateResult.Candidates) != 1 || candidateResult.Candidates[0].TaskID != created.TaskID {
		t.Fatalf("independent Turn did not observe the running Task: %+v, %v", checked, err)
	}
	checkpointResult(checkCall.CallID, 4, "16")
	newArguments, err := json.Marshal(map[string]string{"snapshot_id": candidateResult.SnapshotID, "candidate_call_id": checkCall.CallID,
		"title": "Other synthetic work", "objective": "Complete a separate independent work item", "done_when": "Its own evidence is available"})
	if err != nil {
		t.Fatal(err)
	}
	independentCall := app.ModelToolCall{CallID: "independent-create-002", Name: app.MainConversationCreateTaskToolName, Arguments: string(newArguments)}
	issue("independent-create-model-002", 4, independentCall)
	independent, err := independentBroker.Execute(ctx, app.MainConversationToolCall{Claim: claim, Identity: identity,
		ThroughSequence: 4, ModelCallID: "independent-create-model-002", Call: independentCall})
	var second app.ConversationTaskHandoffResult
	if err != nil || independent.Status != app.AgentToolSucceeded || json.Unmarshal([]byte(independent.Output), &second) != nil ||
		!domain.ValidTaskID(second.TaskID) || second.TaskID == created.TaskID {
		t.Fatalf("independent Turn did not create a distinct Task: %+v, %v", independent, err)
	}
}
