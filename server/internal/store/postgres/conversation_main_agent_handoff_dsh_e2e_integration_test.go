package postgres

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"
	"morde/server/internal/domain/identity"
)

type handoffRealDSHModel struct {
	calls    atomic.Int32
	snapshot string
}

func (m *handoffRealDSHModel) Complete(_ context.Context, _ app.ModelRequest) (app.ModelResponse, error) {
	usage := app.ModelUsage{Known: true, InputTokens: 12, OutputTokens: 4}
	switch m.calls.Add(1) {
	case 1:
		return app.ModelResponse{ToolCalls: []app.ModelToolCall{{CallID: "real_candidate_1", Name: app.CloudDSHMainConversationTasksToolName, Arguments: `{"action":"candidates"}`}}, StopReason: "tool_calls", Usage: usage}, nil
	case 2:
		return app.ModelResponse{ToolCalls: []app.ModelToolCall{{CallID: "real_create_1", Name: app.MainConversationCreateTaskToolName,
			Arguments: fmt.Sprintf(`{"snapshot_id":%q,"candidate_call_id":"real_candidate_1","title":"Synthetic work","objective":"Complete the isolated work","done_when":"The evidence is available"}`, m.snapshot)}}, StopReason: "tool_calls", Usage: usage}, nil
	case 3:
		return app.ModelResponse{Text: `{"action":"reply","reply":"已创建任务，正在准备交接。"}`, StopReason: "stop", Usage: usage}, nil
	default:
		return app.ModelResponse{}, errors.New("unexpected model dispatch")
	}
}
func (*handoffRealDSHModel) Check(context.Context, app.ModelEndpoint) (app.ModelCapabilities, error) {
	return app.ModelCapabilities{}, errors.New("not used")
}

type handoffRealDSHCandidates struct{ snapshot string }

func (*handoffRealDSHCandidates) Definition() app.AgentToolDefinition {
	return app.AgentToolDefinition{ModelTool: app.ModelTool{Name: app.CloudDSHMainConversationTasksToolName, Description: "Inspect current candidate Tasks.",
		Parameters: json.RawMessage(`{"type":"object","properties":{"action":{"type":"string","enum":["candidates"]}},"required":["action"],"additionalProperties":false}`)}}
}
func (tool *handoffRealDSHCandidates) Execute(_ context.Context, _ app.ConversationRouteClaim, call app.ModelToolCall) (app.AgentToolResult, error) {
	return app.AgentToolResult{Status: app.AgentToolSucceeded, Output: fmt.Sprintf(`{"status":"ok","tool_call_id":%q,"selection_required":true,"candidates":[],"incomplete":false,"snapshot_id":%q}`, call.CallID, tool.snapshot)}, nil
}

type handoffNodeProcess struct {
	cmd    *exec.Cmd
	input  io.WriteCloser
	frames chan map[string]json.RawMessage
	done   chan error
	stderr bytes.Buffer
}

func startHandoffNode(t *testing.T, ctx context.Context) *handoffNodeProcess {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node.js unavailable")
	}
	script, err := filepath.Abs(filepath.Join("..", "..", "..", "..", "runtime", "morde-cloud-runtime", "bin.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, node, script)
	cmd.Dir = filepath.Dir(script)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "LANG=C.UTF-8", "NODE_ENV=production"}
	input, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	output, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	p := &handoffNodeProcess{cmd: cmd, input: input, frames: make(chan map[string]json.RawMessage, 128), done: make(chan error, 1)}
	cmd.Stderr = &p.stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		scanner := bufio.NewScanner(output)
		scanner.Buffer(make([]byte, 4096), 2<<20)
		for scanner.Scan() {
			var frame map[string]json.RawMessage
			if json.Unmarshal(scanner.Bytes(), &frame) != nil {
				break
			}
			p.frames <- frame
		}
		close(p.frames)
	}()
	go func() { p.done <- cmd.Wait() }()
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = input.Close()
	})
	return p
}
func (p *handoffNodeProcess) send(t *testing.T, frame map[string]any) {
	t.Helper()
	data, err := json.Marshal(frame)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = p.input.Write(append(data, '\n')); err != nil {
		t.Fatalf("write DSH frame: %v", err)
	}
}
func (p *handoffNodeProcess) next(t *testing.T, ctx context.Context) map[string]json.RawMessage {
	t.Helper()
	select {
	case frame, ok := <-p.frames:
		if !ok {
			t.Fatalf("DSH exited without a frame: %s", p.stderr.String())
		}
		return frame
	case <-ctx.Done():
		t.Fatalf("DSH timed out: %s", p.stderr.String())
		return nil
	}
}
func handoffFrameString(frame map[string]json.RawMessage, key string) string {
	var value string
	_ = json.Unmarshal(frame[key], &value)
	return value
}
func handoffFrameInt(frame map[string]json.RawMessage, key string) int64 {
	var value int64
	_ = json.Unmarshal(frame[key], &value)
	return value
}
func handoffIdentity(identityValue app.ConversationMainAgentIdentity) map[string]any {
	return map[string]any{"context_role": "main_conversation", "conversation_id": identityValue.ConversationID, "owner_id": identityValue.OwnerID,
		"actor_id": identityValue.ActorID, "agent_id": identityValue.AgentID, "generation": identityValue.Generation, "session_id": identityValue.SessionID}
}
func handoffResponse(identityValue app.ConversationMainAgentIdentity, kind, id string) map[string]any {
	frame := handoffIdentity(identityValue)
	frame["type"] = kind
	frame["id"] = id
	return frame
}
func handoffSendModel(t *testing.T, p *handoffNodeProcess, identityValue app.ConversationMainAgentIdentity, id string, response app.ModelResponse) {
	t.Helper()
	chunks := make([]any, 0, 8)
	if response.Text != "" {
		chunks = append(chunks, map[string]any{"type": "block-start", "index": 0, "blockType": "text"},
			map[string]any{"type": "text-delta", "index": 0, "text": response.Text}, map[string]any{"type": "block-end", "index": 0, "block": map[string]any{"type": "text", "text": response.Text}})
	}
	for i, call := range response.ToolCalls {
		chunks = append(chunks, map[string]any{"type": "tool-call-delta", "index": i, "id": call.CallID, "name": call.Name, "argumentsDelta": call.Arguments})
	}
	reason := "stop"
	if len(response.ToolCalls) > 0 {
		reason = "tool-calls"
	}
	chunks = append(chunks, map[string]any{"type": "usage", "usage": map[string]any{"inputTokens": response.Usage.InputTokens, "outputTokens": response.Usage.OutputTokens}},
		map[string]any{"type": "finish", "reason": map[string]any{"kind": reason}})
	for index, chunk := range chunks {
		frame := handoffResponse(identityValue, "model_chunk", id)
		frame["index"] = index
		frame["chunk"] = chunk
		p.send(t, frame)
	}
	frame := handoffResponse(identityValue, "model_end", id)
	frame["ok"] = true
	p.send(t, frame)
}

func TestMainAgentRealDSHAndPostgresRecoverFailedHandoffWithHistory(t *testing.T) {
	testMainAgentRealDSHHandoffRecovery(t, false)
}

func TestMainAgentRealDSHAndPostgresRecoverExpiredHandoffWithHistory(t *testing.T) {
	testMainAgentRealDSHHandoffRecovery(t, true)
}

func TestMainAgentFailedTurnCannotRetryAnUnrelatedAttachedTask(t *testing.T) {
	ctx := context.Background()
	f := newRouteActionsTestFixture(t)
	prior := f.receive(t, "unrelated-task-prior", "Create unrelated work.", app.ConversationRoutingInput{})
	snapshot, err := f.store.LoadConversationRouteSnapshot(ctx, prior)
	if err != nil {
		t.Fatal(err)
	}
	snapshot.Context.ModelID = prior.Input.ModelID
	if err := f.store.ApplyConversationRoute(ctx, prior, snapshot, app.ConversationRouteDecision{Action: app.ConversationRouteNew}); err != nil {
		t.Fatal(err)
	}
	var otherTask string
	if err := f.store.pool.QueryRow(ctx, `SELECT task_id FROM conversation_messages WHERE id=$1`, prior.Message.ID).Scan(&otherTask); err != nil {
		t.Fatal(err)
	}
	claim := f.receiveMainAgent(t, "unrelated-task-failed-turn", "A different request.", app.ConversationRoutingInput{})
	if _, err := f.store.pool.Exec(ctx, `UPDATE conversation_messages SET task_id=$2 WHERE id=$1`, claim.Message.ID, otherTask); err != nil {
		t.Fatal(err)
	}
	if err := f.store.FailConversationRoute(ctx, claim, "model_unavailable"); err != nil {
		t.Fatal(err)
	}
	principal := identity.Principal{UserID: f.ownerID, Kind: identity.KindSession, TokenID: claim.Authorization.TokenID}
	eligibility, err := f.store.GetConversationMessageRetryEligibility(ctx, principal, "", f.conversation.ID, claim.Message.ID, f.instanceID)
	if err != nil || eligibility.Eligible || eligibility.Reason != app.ConversationMessageRetryReasonTaskAttached {
		t.Fatalf("unrelated Task was accepted for retry: %+v err=%v", eligibility, err)
	}
	if err := f.store.RetryConversationRoute(ctx, principal, "", f.conversation.ID, claim.Message.ID, f.instanceID, "unrelated-task-retry"); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("unrelated Task retry was not rejected: %v", err)
	}
}

func testMainAgentRealDSHHandoffRecovery(t *testing.T, expired bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	f := newRouteActionsTestFixture(t)
	prior := f.receive(t, "real-handoff-prior-001", "Remember the preferred format is concise.", app.ConversationRoutingInput{})
	priorSnapshot, err := f.store.LoadConversationRouteSnapshot(ctx, prior)
	if err != nil {
		t.Fatal(err)
	}
	priorSnapshot.Context.ModelID = prior.Input.ModelID
	if err := f.store.ApplyConversationRoute(ctx, prior, priorSnapshot, app.ConversationRouteDecision{Action: app.ConversationRouteReply, Reply: "我会保持简洁。"}); err != nil {
		t.Fatal(err)
	}
	claim := f.receiveMainAgent(t, "real-handoff-turn-001", "Create a tracked task.", app.ConversationRoutingInput{})
	identityValue := app.ConversationMainAgentIdentityForClaim(claim)
	initialSnapshot, err := f.store.LoadConversationRouteSnapshot(ctx, claim)
	if err != nil {
		t.Fatal(err)
	}
	if len(initialSnapshot.Context.History) == 0 {
		t.Fatal("fixture lacks prior conversation history")
	}
	initialSnapshot.Context.ModelID = claim.Input.ModelID
	input, err := app.ConversationRouteMainAgentToolModelRequest(initialSnapshot.Context)
	if err != nil {
		t.Fatal(err)
	}
	originalEnvelope, err := json.Marshal(map[string]string{"route_policy": input.Instructions, "authorized_route_context": input.Input[0].Text})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(originalEnvelope, []byte("preferred format")) {
		t.Fatal("initial envelope did not contain the prior conversation")
	}
	sealer := f.store.operationResultSealer.Load()
	checkpoints, err := app.NewConversationMainAgentCheckpointService(f.store, sealer)
	if err != nil {
		t.Fatal(err)
	}
	originalEnvelope, err = checkpoints.BindTurnInput(ctx, claim, identityValue, originalEnvelope)
	if err != nil {
		t.Fatal(err)
	}
	candidates, err := f.store.CaptureConversationTaskCandidateSnapshot(ctx, claim)
	if err != nil || candidates.SnapshotID == "" {
		t.Fatalf("candidates=%+v %v", candidates, err)
	}
	candidateTool := &handoffRealDSHCandidates{snapshot: candidates.SnapshotID}
	createTool, err := app.NewMainConversationCreateTask(f.store)
	if err != nil {
		t.Fatal(err)
	}
	broker, err := app.NewMainConversationToolBroker(f.store, sealer, candidateTool, createTool)
	if err != nil {
		t.Fatal(err)
	}
	definitions := broker.Definitions()
	toolPayload := make([]map[string]any, 0, len(definitions))
	for _, definition := range definitions {
		toolPayload = append(toolPayload, map[string]any{"name": definition.Name, "description": definition.Description, "parameters": definition.Parameters})
	}
	cipher, err := sealer.Seal([]byte("synthetic-local-key"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.pool.Exec(ctx, `UPDATE model_connections SET capability_tools=true,api_key_cipher=$2,base_url='https://model.example/v1',
context_window_tokens=32768,context_window_override_tokens=32768,context_window_source='legacy_manual' WHERE id=$1`, claim.Input.ModelID, cipher); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.pool.Exec(ctx, `UPDATE model_account_budgets SET token_limit=50000,max_concurrent=4 WHERE owner_id=$1`, f.ownerID); err != nil {
		t.Fatal(err)
	}
	model := &handoffRealDSHModel{snapshot: candidates.SnapshotID}
	models, err := app.NewModelConnectionService(f.store, sealer, model, []string{"model.example"})
	if err != nil {
		t.Fatal(err)
	}
	gateway, err := app.NewModelGatewayService(f.store, models, model)
	if err != nil {
		t.Fatal(err)
	}
	if err := gateway.SetModelResponseSealer(sealer); err != nil {
		t.Fatal(err)
	}
	start := func(p *handoffNodeProcess, current app.ConversationRouteClaim, envelope []byte, head app.ConversationMainAgentCheckpointHead) {
		frame := handoffIdentity(identityValue)
		frame["type"] = "start"
		frame["version"] = 1
		frame["message_id"] = current.Message.ID
		frame["authorization_version"] = current.Authorization.Version
		frame["model"] = current.Input.ModelID
		frame["max_tokens"] = 256
		frame["context_window_tokens"] = 32768
		frame["tools"] = toolPayload
		frame["system_prompt"] = "Use the supplied tools, then return the final response."
		frame["initial_message"] = map[string]any{"message_id": current.Message.ID, "content": string(envelope), "attachment_ids": []string{}}
		frame["resume"] = head.Through >= 0
		if head.Through >= 0 {
			frame["checkpoint_through_seq"] = head.Through
			frame["checkpoint_sha256"] = hex.EncodeToString(head.Digest)
		}
		p.send(t, frame)
	}
	var created app.ConversationTaskHandoffResult
	run := func(p *handoffNodeProcess, current app.ConversationRouteClaim, value app.ConversationRouteContext, stopAtCreate bool) string {
		var trace []string
		for {
			frame := p.next(t, ctx)
			kind := handoffFrameString(frame, "type")
			id := handoffFrameString(frame, "id")
			switch kind {
			case "checkpoint":
				payload := []byte(handoffFrameString(frame, "payload"))
				var checkpoint struct {
					Events []struct {
						Type string `json:"type"`
						Data struct {
							Turn   int             `json:"turn"`
							Reason json.RawMessage `json:"reason"`
							Source json.RawMessage `json:"source"`
						} `json:"data"`
					} `json:"events"`
				}
				if json.Unmarshal(payload, &checkpoint) == nil {
					for _, event := range checkpoint.Events {
						trace = append(trace, fmt.Sprintf("%s turn=%d reason=%s source=%s", event.Type, event.Data.Turn, event.Data.Reason, event.Data.Source))
					}
				}
				digest, err := hex.DecodeString(handoffFrameString(frame, "sha256"))
				if err != nil {
					t.Fatal(err)
				}
				from, through := handoffFrameInt(frame, "from_seq"), handoffFrameInt(frame, "through_seq")
				if _, err := checkpoints.Save(ctx, app.ConversationMainAgentCheckpointCommand{Claim: current, Identity: identityValue, From: from, Through: through, Digest: digest, Payload: payload}); err != nil {
					t.Fatalf("save real DSH checkpoint: %v", err)
				}
				ack := handoffResponse(identityValue, "checkpoint_ack", id)
				ack["ok"] = true
				ack["through_seq"] = through
				ack["sha256"] = hex.EncodeToString(digest)
				p.send(t, ack)
			case "checkpoint_read":
				head, err := checkpoints.Head(ctx, current, identityValue)
				if err != nil {
					t.Fatal(err)
				}
				page, err := checkpoints.ReadPage(ctx, app.ConversationMainAgentCheckpointPageRequest{Claim: current, Identity: identityValue, From: handoffFrameInt(frame, "from_seq"), Through: head.Through, ThroughDigest: head.Digest})
				if err != nil {
					t.Fatal(err)
				}
				response := handoffResponse(identityValue, "checkpoint_page", id)
				response["ok"] = true
				response["from_seq"] = page.From
				response["through_seq"] = page.Through
				response["payload"] = string(page.Payload)
				response["sha256"] = hex.EncodeToString(page.Digest)
				p.send(t, response)
			case "model":
				trace = append(trace, "model")
				response, err := gateway.CompleteMainConversationModel(ctx, current, value, identityValue, handoffFrameInt(frame, "through_seq"), frame["request"], definitions)
				if err != nil {
					t.Fatalf("real DSH model admission (before interruption=%t): %v", stopAtCreate, err)
				}
				handoffSendModel(t, p, identityValue, id, response)
			case "tool_call":
				trace = append(trace, "tool "+handoffFrameString(frame, "name"))
				call := app.ModelToolCall{CallID: handoffFrameString(frame, "call_id"), Name: handoffFrameString(frame, "name"), Arguments: string(frame["arguments"])}
				toolCall := app.MainConversationToolCall{Claim: current, Identity: identityValue, ThroughSequence: handoffFrameInt(frame, "through_seq"), Call: call}
				if call.Name == app.MainConversationCreateTaskToolName && stopAtCreate {
					toolCall.RequestDigest, err = app.MainConversationToolRequestDigest(call)
					if err != nil {
						t.Fatal(err)
					}
					receipt, err := f.store.PrepareMainConversationToolCall(ctx, toolCall)
					if err != nil {
						t.Fatal(err)
					}
					toolCall.ModelCallID = receipt.ModelCallID
					if err := f.store.BeginMainConversationToolCall(ctx, toolCall); err != nil {
						t.Fatal(err)
					}
					command, err := app.ParseMainConversationCreateTaskCommand(current, call)
					if err != nil {
						t.Fatal(err)
					}
					created, err = f.store.CreateConversationTaskHandoff(ctx, command)
					if err != nil {
						t.Fatalf("commit real handoff: %v", err)
					}
					_ = p.cmd.Process.Kill()
					<-p.done
					return "interrupted"
				}
				result, err := broker.Execute(ctx, toolCall)
				if err != nil {
					t.Fatalf("real DSH tool replay: %v", err)
				}
				response := handoffResponse(identityValue, "tool_result", id)
				response["call_id"] = call.CallID
				response["status"] = result.Status
				response["output"] = result.Output
				p.send(t, response)
			case "main_conversation_settled":
				return handoffFrameString(frame, "result")
			case "failed":
				t.Fatalf("real DSH failed (before interruption=%t): %s trace=%v", stopAtCreate, handoffFrameString(frame, "reason"), trace)
			}
		}
	}
	first := startHandoffNode(t, ctx)
	if handoffFrameString(first.next(t, ctx), "type") != "ready" {
		t.Fatal("DSH not ready")
	}
	start(first, claim, originalEnvelope, app.ConversationMainAgentCheckpointHead{Through: -1})
	if got := run(first, claim, initialSnapshot.Context, true); got != "interrupted" || created.TaskID == "" {
		t.Fatalf("initial run=%q handoff=%+v", got, created)
	}
	if _, found, err := f.store.ClaimNextTask(ctx, "early-handoff-worker", time.Minute); err != nil || found {
		t.Fatalf("unconfirmed handoff claimed found=%v err=%v", found, err)
	}
	if expired {
		if _, err := f.store.pool.Exec(ctx, `UPDATE conversation_message_routes SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE message_id=$1`, claim.Message.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := f.store.pool.Exec(ctx, `UPDATE conversation_main_agent_session_leases SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE active_message_id=$1`, claim.Message.ID); err != nil {
			t.Fatal(err)
		}
	} else {
		if err := f.store.FailConversationRoute(ctx, claim, "model_unavailable"); err != nil {
			t.Fatal(err)
		}
		principal := identity.Principal{UserID: f.ownerID, Kind: identity.KindSession, TokenID: claim.Authorization.TokenID}
		page, err := f.store.ListMessages(ctx, f.ownerID, f.conversation.ID, app.PageRequest{Limit: 20})
		if err != nil {
			t.Fatal(err)
		}
		var projected *conversation.Message
		for index := range page.Items {
			if page.Items[index].ID == claim.Message.ID {
				projected = &page.Items[index]
			}
		}
		if projected == nil || projected.TaskID != created.TaskID || projected.DeliveryStatus != conversation.DeliveryPending ||
			projected.RoutingStatus != conversation.RoutingFailed || projected.RoutingFailureReason != "model_unavailable" {
			t.Fatalf("failed message lost its Task or failure projection: %+v", projected)
		}
		eligibility, err := f.store.GetConversationMessageRetryEligibility(ctx, principal, "", f.conversation.ID, claim.Message.ID, f.instanceID)
		if err != nil || !eligibility.Eligible {
			t.Fatalf("committed handoff could not be retried: %+v err=%v", eligibility, err)
		}
		if err := f.store.RetryConversationRoute(ctx, principal, "", f.conversation.ID, claim.Message.ID, f.instanceID, "real-handoff-retry-001"); err != nil {
			t.Fatalf("retry route: %v", err)
		}
	}
	restarted, found, err := f.store.ClaimConversationRoute(ctx, "real-restart-worker", time.Minute)
	if err != nil || !found {
		t.Fatalf("retry claim found=%v err=%v", found, err)
	}
	currentSnapshot, err := f.store.LoadConversationRouteSnapshot(ctx, restarted)
	if err != nil {
		t.Fatal(err)
	}
	currentSnapshot.Context.ModelID = restarted.Input.ModelID
	modelContext := currentSnapshot.Context
	modelContext.History = nil
	modelContext.HistoryIncomplete = false
	modelContext.CompactMainAgentPriorRequestPreviews = true
	updated, err := app.ConversationRouteMainAgentToolModelRequest(modelContext)
	if err != nil {
		t.Fatal(err)
	}
	candidateEnvelope, _ := json.Marshal(map[string]string{"route_policy": updated.Instructions, "authorized_route_context": updated.Input[0].Text})
	if bytes.Equal(candidateEnvelope, originalEnvelope) {
		t.Fatal("fixture did not exercise changed history projection")
	}
	stableEnvelope, err := checkpoints.BindTurnInput(ctx, restarted, identityValue, candidateEnvelope)
	if err != nil || !bytes.Equal(stableEnvelope, originalEnvelope) {
		t.Fatalf("resume Turn input: %v", err)
	}
	head, err := checkpoints.Head(ctx, restarted, identityValue)
	if err != nil || head.Through < 0 {
		t.Fatalf("checkpoint head=%+v err=%v", head, err)
	}
	second := startHandoffNode(t, ctx)
	if handoffFrameString(second.next(t, ctx), "type") != "ready" {
		t.Fatal("restarted DSH not ready")
	}
	start(second, restarted, stableEnvelope, head)
	final := run(second, restarted, currentSnapshot.Context, false)
	if !strings.Contains(final, "正在准备交接") || model.calls.Load() != 3 {
		t.Fatalf("final=%q model calls=%d", final, model.calls.Load())
	}
	finalSnapshot, err := f.store.LoadConversationRouteSnapshot(ctx, restarted)
	if err != nil {
		t.Fatal(err)
	}
	finalSnapshot.Context.ModelID = restarted.Input.ModelID
	decision := app.ParseMainConversationRouteDecisionForContext(final, finalSnapshot.Context)
	decision.ModelOutput = final
	if decision.InvalidOutput {
		t.Fatalf("invalid recovered reply: %+v", decision)
	}
	if err := f.store.ApplyConversationRoute(ctx, restarted, finalSnapshot, decision); err != nil {
		t.Fatalf("could not publish recovered reply: %+v: %v", decision, err)
	}
	claimed, found, err := f.store.ClaimNextTask(ctx, "final-handoff-worker", time.Minute)
	if err != nil || !found || claimed.ID != created.TaskID {
		t.Fatalf("recovered Task not claimable: %+v found=%v err=%v", claimed, found, err)
	}
	var count int
	if err := f.store.pool.QueryRow(ctx, `SELECT count(*) FROM tasks WHERE conversation_id=$1`, f.conversation.ID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("duplicate tasks=%d err=%v", count, err)
	}
	_ = second.input.Close()
	<-second.done
}
