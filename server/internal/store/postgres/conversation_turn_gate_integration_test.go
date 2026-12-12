package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/host"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
)

type turnGateFixture struct {
	route     routeActionsTestFixture
	claim     app.ConversationRouteClaim
	call      app.MainConversationToolCall
	service   *app.ConversationTurnGateService
	principal identity.Principal
	hostID    string
}

func newTurnGateFixture(t *testing.T, name string, withHost bool, sharedHost ...bool) turnGateFixture {
	t.Helper()
	ctx := context.Background()
	f := newRouteActionsTestFixture(t)
	input := app.ConversationRoutingInput{}
	var hostID string
	if withHost {
		hostOwnerID := f.ownerID
		if len(sharedHost) != 0 && sharedHost[0] {
			hostOwnerID = createPreRetirementTestUser(t, f.store, 2, 2000, 4096).ID
		}
		computer := createRunningControlHost(t, ctx, f.store, hostOwnerID, host.ControlAI, 2)
		hostID = computer.ID
		if hostOwnerID != f.ownerID {
			if _, err := f.store.UpsertHostMember(ctx, host.Member{HostID: hostID, OwnerID: hostOwnerID,
				UserID: f.ownerID, Permissions: []host.Permission{host.PermissionDesktopControl}}); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := f.store.pool.Exec(ctx, `UPDATE hosts SET runtime_generation=3,runtime_instance_id='turn_gate_runtime' WHERE id=$1`, hostID); err != nil {
			t.Fatal(err)
		}
		input.HostID = hostID
	}
	claim := prepareConversationMainAgentCheckpointClaim(t, f, f.receiveMainAgent(t, name+"-message", "Please help", input))
	call, service := seedTurnGateCall(t, f.store, claim, withHost)
	return turnGateFixture{route: f, claim: claim, call: call, service: service, hostID: hostID,
		principal: identity.Principal{UserID: f.ownerID, Role: identity.RoleUser, Kind: identity.KindSession, TokenID: f.authorization.TokenID}}
}

func seedTurnGateCall(t *testing.T, store *Store, claim app.ConversationRouteClaim, withHost bool) (app.MainConversationToolCall, *app.ConversationTurnGateService) {
	t.Helper()
	ctx := context.Background()
	call := app.MainConversationToolCall{Claim: claim, Identity: app.ConversationMainAgentIdentityForClaim(claim), ThroughSequence: 0,
		ModelCallID: "model_call_gate_1", Call: app.ModelToolCall{CallID: "gate_call_1", Name: "ask_user", Arguments: `{"question":"Which option?"}`}}
	if withHost {
		call.Call.Name, call.Call.Arguments = "desktop_type", `{"window_id":"0x1","text":"example"}`
	}
	digest, err := app.MainConversationToolRequestDigest(call.Call)
	if err != nil {
		t.Fatal(err)
	}
	call.RequestDigest = digest
	checkpoints, err := app.NewConversationMainAgentCheckpointService(store, store.operationResultSealer.Load())
	if err != nil {
		t.Fatal(err)
	}
	checkpoint, _ := json.Marshal(map[string]any{"header": map[string]any{"id": call.Identity.SessionID}, "from_seq": 0,
		"events": []any{map[string]any{"seq": 0, "type": "tool/call", "data": map[string]any{"callId": call.Call.CallID}}}})
	checkpointDigest := sha256.Sum256(checkpoint)
	if _, err := checkpoints.Save(ctx, app.ConversationMainAgentCheckpointCommand{Claim: claim, Identity: call.Identity,
		From: 0, Through: 0, Payload: checkpoint, Digest: checkpointDigest[:]}); err != nil {
		t.Fatal(err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := store.pool.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO model_call_ledger(owner_id,source,call_id,request_digest,model_id,provider_model,reserved_tokens,state)
VALUES ($1,'route',$2,decode(repeat('01',32),'hex'),'p1234567','test',10,'dispatched')`, claim.Message.ActorID, call.ModelCallID)
	exec(`INSERT INTO conversation_main_agent_model_calls
(message_id,service_instance_id,owner_id,actor_id,conversation_id,session_id,through_sequence,authorization_version,
call_id,request_digest,model_id,model_version,state,dispatch_lease_owner,dispatch_lease_version,response_ciphertext,response_digest)
VALUES ($1,$2::uuid,$3,$4,$5,$6,0,1,$7,decode(repeat('01',32),'hex'),'p1234567',clock_timestamp(),
'settled','model-worker',1,decode('01','hex'),decode(repeat('02',32),'hex'))`, claim.Message.ID, claim.ServiceInstanceID,
		claim.Message.OwnerID, claim.Message.ActorID, claim.Message.ConversationID, call.Identity.SessionID, call.ModelCallID)
	exec(`INSERT INTO conversation_main_agent_issued_tool_calls
(message_id,session_id,actor_id,call_id,model_call_id,tool_name,request_digest) VALUES ($1,$2,$3,$4,$5,$6,$7)`,
		claim.Message.ID, call.Identity.SessionID, claim.Message.ActorID, call.Call.CallID, call.ModelCallID, call.Call.Name, digest)
	if record, err := store.PrepareMainConversationToolCall(ctx, call); err != nil || record.State != "prepared" {
		t.Fatalf("prepare original model call: %+v %v", record, err)
	}
	service, err := app.NewConversationTurnGateService(store, store.operationResultSealer.Load())
	if err != nil {
		t.Fatal(err)
	}
	return call, service
}

func (f turnGateFixture) create(t *testing.T, expires *time.Time) app.ConversationTurnGate {
	t.Helper()
	gate, replayed, err := f.service.Prepare(context.Background(), f.call, expires)
	if err != nil || replayed || gate.Status != "pending" {
		t.Fatalf("prepare Turn gate: %+v replayed=%t err=%v", gate, replayed, err)
	}
	return gate
}

func (f turnGateFixture) waitForAnswer(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	updated, err := f.route.store.pool.Exec(ctx, `UPDATE conversation_message_routes SET state='waiting_user',
aggregation_state='settled',lease_owner='',lease_expires_at=NULL,lease_version=lease_version+1,failure_reason=''
WHERE service_instance_id=$1::uuid AND message_id=$2 AND owner_id=$3 AND actor_id=$4 AND conversation_id=$5
 AND state='processing' AND lease_owner=$6 AND lease_version=$7`, f.claim.ServiceInstanceID, f.claim.Message.ID,
		f.claim.Message.OwnerID, f.claim.Message.ActorID, f.claim.Message.ConversationID, f.claim.LeaseOwner, f.claim.LeaseVersion)
	if err != nil || updated.RowsAffected() != 1 {
		t.Fatalf("park original Turn for user answer: rows=%d err=%v", updated.RowsAffected(), err)
	}
	updated, err = f.route.store.pool.Exec(ctx, `UPDATE conversation_main_agent_session_leases
SET active_message_id=NULL,lease_owner='',lease_expires_at=NULL
WHERE service_instance_id=$1::uuid AND owner_id=$2 AND actor_id=$3 AND conversation_id=$4 AND active_message_id=$5
 AND lease_owner=$6 AND lease_version=$7`, f.claim.ServiceInstanceID, f.claim.Message.OwnerID, f.claim.Message.ActorID,
		f.claim.Message.ConversationID, f.claim.Message.ID, f.claim.LeaseOwner, f.claim.MainAgentSessionLeaseVersion)
	if err != nil || updated.RowsAffected() != 1 {
		t.Fatalf("release original main Agent session lease: rows=%d err=%v", updated.RowsAffected(), err)
	}
}

func (f turnGateFixture) claimResumed(t *testing.T) app.ConversationRouteClaim {
	t.Helper()
	claim, found, err := f.route.store.ClaimConversationRoute(context.Background(), "turn-gate-resumed-worker", time.Minute)
	if err != nil || !found || claim.Message.ID != f.claim.Message.ID {
		t.Fatalf("claim resumed clarification Turn: found=%t message=%q err=%v", found, claim.Message.ID, err)
	}
	return claim
}

func (f turnGateFixture) response(gate app.ConversationTurnGate, key string) app.ConversationTurnGateResponse {
	return app.ConversationTurnGateResponse{ConversationID: gate.ConversationID, MessageID: gate.MessageID,
		GateID: gate.ID, Version: gate.Version, IdempotencyKey: key}
}

func TestConversationTurnGateListReturnsOnlyPendingExactMessageRequest(t *testing.T) {
	ctx := context.Background()
	f := newTurnGateFixture(t, "turn-gate-list", false)
	gate := f.create(t, nil)
	f.waitForAnswer(t)
	values, err := f.service.List(ctx, f.principal, gate.ConversationID, gate.MessageID)
	if err != nil || len(values) != 1 || values[0].ID != gate.ID || values[0].Version != gate.Version ||
		values[0].Kind != "clarification" || values[0].Status != "pending" || values[0].Question != gate.Question ||
		len(values[0].RequestDigest) != 0 || len(values[0].AuthorizationDigest) != 0 || len(values[0].CheckpointDigest) != 0 ||
		values[0].ServiceInstanceID != "" || values[0].ActorID != "" {
		t.Fatalf("pending request projection = %#v err=%v", values, err)
	}
	wrongMessageID := mustID(t, domain.NewMessageID)
	values, err = f.service.List(ctx, f.principal, gate.ConversationID, wrongMessageID)
	if err != nil || len(values) != 0 {
		t.Fatalf("different message returned request = %#v err=%v", values, err)
	}
	response := f.response(gate, "turn-gate-list-answer")
	response.Answer = "The second option"
	if _, _, err := f.service.Respond(ctx, f.principal, response); err != nil {
		t.Fatal(err)
	}
	values, err = f.service.List(ctx, f.principal, gate.ConversationID, gate.MessageID)
	if err != nil || len(values) != 0 {
		t.Fatalf("resolved request remained in pending projection = %#v err=%v", values, err)
	}
}

func TestConversationTurnGateClarificationIsEncryptedAndResumesExactCall(t *testing.T) {
	ctx := context.Background()
	f := newTurnGateFixture(t, "turn-gate-question", false)
	gate := f.create(t, nil)
	if gate.Kind != "clarification" || gate.Question != "Which option?" {
		t.Fatalf("unexpected clarification: %+v", gate)
	}
	repeated, replayed, err := f.service.Prepare(ctx, f.call, nil)
	if err != nil || !replayed || repeated.ID != gate.ID || repeated.Version != gate.Version {
		t.Fatalf("prepare replay = %+v replayed=%t err=%v", repeated, replayed, err)
	}
	if _, _, err := f.service.ReadResolved(ctx, f.call); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("unanswered gate was readable as resolved: %v", err)
	}
	question, found, err := f.service.PendingQuestionForClaim(ctx, f.claim)
	if err != nil || !found || question != gate.Question {
		t.Fatalf("pending question for current Turn = %q found=%t err=%v", question, found, err)
	}
	f.waitForAnswer(t)
	response := f.response(gate, "turn-gate-answer-01")
	response.Answer = "The second option"
	answered, replayed, err := f.service.Respond(ctx, f.principal, response)
	if err != nil || replayed || answered.Status != string(task.ClarificationAnswered) || answered.ResponseCiphertext != nil {
		t.Fatalf("answer = %+v replayed=%t err=%v", answered, replayed, err)
	}
	var ciphertext []byte
	if err := f.route.store.pool.QueryRow(ctx, `SELECT response_ciphertext FROM conversation_turn_gates WHERE id=$1`, gate.ID).Scan(&ciphertext); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(ciphertext, []byte(response.Answer)) {
		t.Fatal("Turn answer was stored in plaintext")
	}
	_, replayed, err = f.service.Respond(ctx, f.principal, response)
	if err != nil || !replayed {
		t.Fatalf("idempotent answer replay = %t %v", replayed, err)
	}
	changed := response
	changed.Answer = "The first option"
	if _, _, err := f.service.Respond(ctx, f.principal, changed); domain.CodeOf(err) != domain.CodeIdempotencyConflict {
		t.Fatalf("same key with different answer = %v", err)
	}
	resumed := f.claimResumed(t)
	resolutions, err := f.service.ResolutionsForClaim(ctx, resumed)
	if err != nil || len(resolutions) != 1 || resolutions[0].RequestID != gate.ID || resolutions[0].CallID != f.call.Call.CallID ||
		resolutions[0].RequestKind != "clarification" || resolutions[0].Output != response.Answer {
		t.Fatalf("resumed DSH gate resolution = %+v err=%v", resolutions, err)
	}
	var toolState string
	if err := f.route.store.pool.QueryRow(ctx, `SELECT state FROM conversation_main_agent_tool_calls WHERE message_id=$1 AND call_id=$2`,
		gate.MessageID, gate.CallID).Scan(&toolState); err != nil || toolState != "prepared" {
		t.Fatalf("answer unexpectedly dispatched tool: state=%q err=%v", toolState, err)
	}
	// Emulate a later Worker lease. The durable answer is still tied to the
	// same message, call and unchanged checkpoint, not to the old lease.
	if _, err := f.route.store.pool.Exec(ctx, `UPDATE conversation_message_routes SET lease_owner='gate-restart',lease_version=lease_version+1,
lease_expires_at=clock_timestamp()+interval '1 minute' WHERE message_id=$1`, gate.MessageID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.route.store.pool.Exec(ctx, `UPDATE conversation_main_agent_session_leases SET lease_owner='gate-restart',
lease_version=lease_version+1,lease_expires_at=clock_timestamp()+interval '1 minute' WHERE active_message_id=$1`, gate.MessageID); err != nil {
		t.Fatal(err)
	}
	restarted := f.call
	restarted.Claim.LeaseOwner, restarted.Claim.LeaseVersion = "gate-restart", f.call.Claim.LeaseVersion+1
	restarted.Claim.MainAgentSessionLeaseVersion++
	if _, _, err := f.service.ReadResolved(ctx, f.call); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("old lease read resolved answer: %v", err)
	}
	if _, answer, err := f.service.ReadResolved(ctx, restarted); err != nil || answer != response.Answer {
		t.Fatalf("new lease did not recover exact answer: %q %v", answer, err)
	}
}

func TestConversationTurnGateApprovalRequiresExactCurrentHost(t *testing.T) {
	for _, decision := range []task.PendingDecision{task.PendingDecisionApprove, task.PendingDecisionReject} {
		t.Run(string(decision), func(t *testing.T) {
			ctx := context.Background()
			f := newTurnGateFixture(t, "turn-gate-approval-"+string(decision), true)
			gate := f.create(t, nil)
			if gate.Kind != "approval" || gate.Host.ID != f.hostID || gate.Host.RuntimeGeneration != 3 || gate.Host.ControlVersion != 2 {
				t.Fatalf("Host approval not server-bound: %+v", gate)
			}
			response := f.response(gate, "turn-gate-decision-01")
			response.Decision = decision
			resolved, replayed, err := f.service.Respond(ctx, f.principal, response)
			expected := string(task.PendingRequestApproved)
			if decision == task.PendingDecisionReject {
				expected = string(task.PendingRequestRejected)
			}
			if err != nil || replayed || resolved.Status != expected {
				t.Fatalf("decision = %+v replayed=%t err=%v", resolved, replayed, err)
			}
			if read, answer, err := f.service.ReadResolved(ctx, f.call); err != nil || read.Status != resolved.Status || answer != "" {
				t.Fatalf("read exact decision = %+v %q %v", read, answer, err)
			}
			var state string
			if err := f.route.store.pool.QueryRow(ctx, `SELECT state FROM conversation_main_agent_tool_calls
WHERE message_id=$1 AND call_id=$2`, gate.MessageID, gate.CallID).Scan(&state); err != nil || state != "prepared" {
				t.Fatalf("decision dispatched an operation: %q %v", state, err)
			}
			if _, err := f.route.store.pool.Exec(ctx, `UPDATE hosts SET control_version=control_version+1 WHERE id=$1`, f.hostID); err != nil {
				t.Fatal(err)
			}
			if _, _, err := f.service.ReadResolved(ctx, f.call); domain.CodeOf(err) != domain.CodeConflict {
				t.Fatalf("changed Host control accepted prior decision: %v", err)
			}
		})
	}
}

func TestConversationTurnGateRejectsCrossScopeStaleAndRevoked(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func(*testing.T, turnGateFixture, app.ConversationTurnGate, *app.ConversationTurnGateResponse)
	}{
		{"wrong version", func(_ *testing.T, _ turnGateFixture, _ app.ConversationTurnGate, r *app.ConversationTurnGateResponse) {
			r.Version++
		}},
		{"wrong message", func(t *testing.T, _ turnGateFixture, _ app.ConversationTurnGate, r *app.ConversationTurnGateResponse) {
			r.MessageID = mustID(t, domain.NewMessageID)
		}},
		{"wrong conversation", func(t *testing.T, _ turnGateFixture, _ app.ConversationTurnGate, r *app.ConversationTurnGateResponse) {
			r.ConversationID = mustID(t, domain.NewConversationID)
		}},
		{"original token revoked", func(t *testing.T, f turnGateFixture, _ app.ConversationTurnGate, _ *app.ConversationTurnGateResponse) {
			if _, err := f.route.store.pool.Exec(context.Background(), `UPDATE tokens SET revoked_at=clock_timestamp() WHERE id=$1`, f.route.authorization.TokenID); err != nil {
				t.Fatal(err)
			}
		}},
		{"Host generation changed", func(t *testing.T, f turnGateFixture, _ app.ConversationTurnGate, _ *app.ConversationTurnGateResponse) {
			if _, err := f.route.store.pool.Exec(context.Background(), `UPDATE hosts SET runtime_generation=runtime_generation+1 WHERE id=$1`, f.hostID); err != nil {
				t.Fatal(err)
			}
		}},
		{"original metadata changed", func(t *testing.T, f turnGateFixture, _ app.ConversationTurnGate, _ *app.ConversationTurnGateResponse) {
			if _, err := f.route.store.pool.Exec(context.Background(), `UPDATE conversation_message_routes SET request_metadata=jsonb_set(request_metadata,'{host_id}',to_jsonb('h1234567'::text)) WHERE message_id=$1`, f.claim.Message.ID); err != nil {
				t.Fatal(err)
			}
		}},
		{"checkpoint advanced", func(t *testing.T, f turnGateFixture, _ app.ConversationTurnGate, _ *app.ConversationTurnGateResponse) {
			if _, err := f.route.store.pool.Exec(context.Background(), `UPDATE conversation_main_agent_checkpoint_heads SET through_sequence=through_sequence+1 WHERE session_id=$1`, f.call.Identity.SessionID); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newTurnGateFixture(t, "turn-gate-stale-"+strings.ReplaceAll(test.name, " ", "-"), true)
			gate := f.create(t, nil)
			response := f.response(gate, "turn-gate-reject-stale")
			response.Decision = task.PendingDecisionApprove
			test.mutate(t, f, gate, &response)
			if _, _, err := f.service.Respond(context.Background(), f.principal, response); err == nil {
				t.Fatalf("%s allowed a Turn approval", test.name)
			}
			var status string
			if err := f.route.store.pool.QueryRow(context.Background(), `SELECT status FROM conversation_turn_gates WHERE id=$1`, gate.ID).Scan(&status); err != nil || status != "pending" {
				t.Fatalf("invalid response changed gate: status=%q err=%v", status, err)
			}
		})
	}
}

func TestConversationTurnGateExpiryAndConcurrentAnswers(t *testing.T) {
	t.Run("expired approval", func(t *testing.T) {
		f := newTurnGateFixture(t, "turn-gate-expiry", true)
		expiry := time.Now().Add(time.Hour)
		gate := f.create(t, &expiry)
		if _, err := f.route.store.pool.Exec(context.Background(), `UPDATE conversation_turn_gates SET created_at=clock_timestamp()-interval '2 hours',
expires_at=clock_timestamp()-interval '1 hour' WHERE id=$1`, gate.ID); err != nil {
			t.Fatal(err)
		}
		response := f.response(gate, "turn-gate-expired-01")
		response.Decision = task.PendingDecisionApprove
		if _, _, err := f.service.Respond(context.Background(), f.principal, response); domain.CodeOf(err) != domain.CodeConflict {
			t.Fatalf("expired approval response = %v", err)
		}
		var status string
		if err := f.route.store.pool.QueryRow(context.Background(), `SELECT status FROM conversation_turn_gates WHERE id=$1`, gate.ID).Scan(&status); err != nil || status != "expired" {
			t.Fatalf("expired status = %q %v", status, err)
		}
	})
	t.Run("competing answers", func(t *testing.T) {
		f := newTurnGateFixture(t, "turn-gate-race", false)
		gate := f.create(t, nil)
		f.waitForAnswer(t)
		var wg sync.WaitGroup
		errs := make([]error, 2)
		for i := range errs {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				response := f.response(gate, fmt.Sprintf("turn-gate-race-%02d", i))
				response.Answer = fmt.Sprintf("answer-%d", i)
				_, _, errs[i] = f.service.Respond(context.Background(), f.principal, response)
			}(i)
		}
		wg.Wait()
		if (errs[0] != nil || domain.CodeOf(errs[1]) != domain.CodeConflict) &&
			(errs[1] != nil || domain.CodeOf(errs[0]) != domain.CodeConflict) {
			t.Fatalf("two concurrent different answers = %v", errs)
		}
		resumed := f.claimResumed(t)
		resolutions, err := f.service.ResolutionsForClaim(context.Background(), resumed)
		if err != nil || len(resolutions) != 1 ||
			(resolutions[0].Output != "answer-0" && resolutions[0].Output != "answer-1") {
			t.Fatalf("winning answer resolution = %+v %v", resolutions, err)
		}
	})
	t.Run("same answer retry", func(t *testing.T) {
		f := newTurnGateFixture(t, "turn-gate-same-answer", false)
		gate := f.create(t, nil)
		f.waitForAnswer(t)
		response := f.response(gate, "turn-gate-same-answer")
		response.Answer = "one answer"
		var wg sync.WaitGroup
		var replayed [2]bool
		var errs [2]error
		for i := range errs {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				_, replayed[i], errs[i] = f.service.Respond(context.Background(), f.principal, response)
			}(i)
		}
		wg.Wait()
		if errs[0] != nil || errs[1] != nil || replayed[0] == replayed[1] {
			t.Fatalf("concurrent identical answers = replayed %v, errors %v", replayed, errs)
		}
	})
}

func TestConversationTurnGateRejectsForgedDescriptionsAndUnpreparedCalls(t *testing.T) {
	ctx := context.Background()
	f := newTurnGateFixture(t, "turn-gate-forged", false)
	bad := app.ConversationTurnGateCreate{Call: f.call, ID: mustID(t, domain.NewPendingRequestID),
		Kind: "clarification", Question: "A different question"}
	if _, _, err := f.route.store.CreateConversationTurnGate(ctx, bad); err == nil {
		t.Fatal("forged display text was accepted")
	}
	bad.Question = "Which option?"
	bad.Call.Call.CallID = "never_issued"
	if _, _, err := f.route.store.CreateConversationTurnGate(ctx, bad); err == nil {
		t.Fatal("unissued call was accepted")
	}
	unsupported := f.call
	unsupported.Call.Name, unsupported.Call.Arguments = "file_write", `{"workspace_id":"w1234567","path":"a","content":"x"}`
	unsupported.RequestDigest = nil
	if _, _, err := f.service.Prepare(ctx, unsupported, nil); domain.CodeOf(err) != domain.CodeUnsupported {
		t.Fatalf("unsupported ordinary Turn write was accepted: %v", err)
	}
}

func TestConversationTurnGateHostGrantRevocationSerializesAndCannotBeReused(t *testing.T) {
	ctx := context.Background()
	f := newTurnGateFixture(t, "turn-gate-shared-host", true, true)
	gate := f.create(t, nil)
	if gate.Host.MemberGrantVersion == "" || gate.Host.OwnerID == f.principal.UserID {
		t.Fatal("shared Host did not bind the current member grant")
	}
	tx, err := f.route.store.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, _, err := lockTurnGateEnvironment(ctx, tx, f.principal.UserID, "", gate.Host.ID); err != nil {
		t.Fatal(err)
	}
	other, err := f.route.store.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Rollback(ctx) }()
	if _, err := other.Exec(ctx, `SET LOCAL lock_timeout='150ms'`); err != nil {
		t.Fatal(err)
	}
	_, err = other.Exec(ctx, `UPDATE host_members SET revoked_at=clock_timestamp() WHERE host_id=$1 AND user_id=$2`,
		gate.Host.ID, f.principal.UserID)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
		t.Fatalf("concurrent grant revocation was not serialized: %v", err)
	}
	if err := other.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := f.route.store.RevokeHostMember(ctx, gate.Host.ID, gate.Host.OwnerID, gate.ActorID); err != nil {
		t.Fatal(err)
	}
	response := f.response(gate, "turn-gate-revoked-host")
	response.Decision = task.PendingDecisionApprove
	if _, _, err := f.service.Respond(ctx, f.principal, response); err == nil {
		t.Fatal("revoked Host grant accepted an approval")
	}
	if _, err := f.route.store.UpsertHostMember(ctx, host.Member{HostID: gate.Host.ID, OwnerID: gate.Host.OwnerID,
		UserID: gate.ActorID, Permissions: []host.Permission{host.PermissionDesktopControl}}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.service.Respond(ctx, f.principal, response); err == nil {
		t.Fatal("regranted Host reused an approval for the old grant version")
	}
}

func TestConversationTurnGateProjectMembershipAndActorIsolation(t *testing.T) {
	ctx := context.Background()
	projectFixture := newProjectRouteWorkspaceFixture(t)
	claim := projectFixture.receive(t, "turn-gate-project-message", projectFixture.digest)
	route := routeActionsTestFixture{store: projectFixture.attachment.store}
	claim = prepareConversationMainAgentCheckpointClaim(t, route, claim)
	call, service := seedTurnGateCall(t, route.store, claim, false)
	f := turnGateFixture{route: route, claim: claim, call: call, service: service, principal: projectFixture.attachment.member}
	gate := f.create(t, nil)
	if gate.ProjectID != projectFixture.attachment.projectID || gate.OwnerID == gate.ActorID {
		t.Fatalf("project gate did not bind the actual actor: %+v", gate)
	}
	response := f.response(gate, "turn-gate-project-answer")
	response.Answer = "yes"
	if _, _, err := f.service.Respond(ctx, projectFixture.attachment.owner, response); err == nil {
		t.Fatal("another project member answered the actor's Turn")
	}
	if _, err := route.store.pool.Exec(ctx, `UPDATE project_members SET role='viewer',version=version+1
WHERE project_id=$1 AND user_id=$2`, gate.ProjectID, gate.ActorID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.service.Respond(ctx, f.principal, response); err == nil {
		t.Fatal("a project member with revoked access answered the Turn")
	}
}
