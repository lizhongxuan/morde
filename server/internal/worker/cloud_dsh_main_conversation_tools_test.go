package worker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os/exec"
	"path/filepath"
	"testing"

	"morde/server/internal/app"
	"morde/server/internal/domain/identity"
)

func TestMainConversationRegisteredToolsAreAcceptedByDSH(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node.js is unavailable")
	}
	registered := app.MainConversationBuiltinWebTools(nil)
	registered = append(registered, &app.CloudDSHMainConversationTasks{}, &app.MainConversationCreateTask{})
	definitions := make([]app.AgentToolDefinition, 0, len(registered))
	for _, tool := range registered {
		definitions = append(definitions, tool.Definition())
	}
	if !validCloudDSHToolDefinitions(definitions) {
		for _, definition := range definitions {
			t.Logf("tool %s description bytes=%d schema bytes=%d", definition.Name, len(definition.Description), len(definition.Parameters))
		}
		t.Fatal("Go rejected a registered main Agent tool definition")
	}
	frame := map[string]any{"type": "start", "version": 1, "context_role": "main_conversation", "conversation_id": "c1234567",
		"owner_id": "u1234567", "actor_id": "u1234567", "agent_id": "main_agent", "generation": 1, "session_id": "main_session",
		"message_id": "m1234567", "authorization_version": 1, "model": "p1234567", "tools": cloudDSHToolPayload(definitions),
		"system_prompt": "Use authorized tools.", "initial_message": map[string]any{"message_id": "m1234567", "content": "test", "attachment_ids": []string{}}, "resume": false}
	encoded, err := json.Marshal(frame)
	if err != nil {
		t.Fatal(err)
	}
	command := exec.Command(node, "--input-type=module", "-e", `import fs from 'node:fs'; import { validStart } from './src/engine.mjs'; const value=JSON.parse(fs.readFileSync(0,'utf8')); if (!validStart(value)) process.exit(1);`)
	command.Dir = filepath.Join("..", "..", "..", "runtime", "morde-cloud-runtime")
	command.Stdin = bytes.NewReader(encoded)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("DSH rejected the registered main Agent tool catalog: %v %s", err, output)
	}
}

type mainAgentWorkerModels struct {
	*coordinatorTestModels
	calls  int
	output string
}

func (m *mainAgentWorkerModels) MainConversationToolCapability(context.Context, app.ConversationRouteClaim, string) (bool, error) {
	return true, nil
}
func (m *mainAgentWorkerModels) CompleteMainConversationModel(context.Context, app.ConversationRouteClaim, app.ConversationRouteContext,
	app.ConversationMainAgentIdentity, int64, json.RawMessage, []app.AgentToolDefinition) (app.ModelResponse, error) {
	m.calls++
	if m.calls == 1 {
		return app.ModelResponse{ToolCalls: []app.ModelToolCall{{CallID: "search_1", Name: "morde_web_search", Arguments: `{"query":"public"}`}},
			StopReason: "tool_calls", Usage: app.ModelUsage{Known: true, InputTokens: 3, OutputTokens: 2}}, nil
	}
	return app.ModelResponse{Text: m.output, StopReason: "stop", Usage: app.ModelUsage{Known: true, InputTokens: 4, OutputTokens: 2}}, nil
}
func (*mainAgentWorkerModels) RecoverMainConversationModelOutput(context.Context, app.ConversationRouteClaim,
	app.ConversationRouteContext, app.ConversationMainAgentIdentity) (app.ModelResponse, error) {
	return app.ModelResponse{}, errors.New("unexpected recovery")
}

type mainAgentWorkerTool struct{ calls int }

func (*mainAgentWorkerTool) Definition() app.AgentToolDefinition {
	return app.AgentToolDefinition{ModelTool: app.ModelTool{Name: "morde_web_search", Description: "Search public sources",
		Parameters: json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}},"required":["query"],"additionalProperties":false}`)}, RequiredScope: identity.ScopeTaskRead}
}
func (tool *mainAgentWorkerTool) Execute(_ context.Context, _ app.ConversationRouteClaim, call app.ModelToolCall) (app.AgentToolResult, error) {
	tool.calls++
	if call.CallID != "search_1" {
		return app.AgentToolResult{}, errors.New("unexpected call")
	}
	return app.AgentToolResult{Status: app.AgentToolSucceeded, Output: "Source: https://example.test"}, nil
}

type mainAgentWorkerToolStore struct {
	dispatched     int
	settled        int
	renderedDigest []byte
}

func (*mainAgentWorkerToolStore) PrepareMainConversationToolCall(_ context.Context, call app.MainConversationToolCall) (app.MainConversationToolRecord, error) {
	return app.MainConversationToolRecord{State: "prepared", ModelCallID: call.ModelCallID}, nil
}
func (s *mainAgentWorkerToolStore) BeginMainConversationToolCall(context.Context, app.MainConversationToolCall) error {
	s.dispatched++
	return nil
}
func (s *mainAgentWorkerToolStore) SettleMainConversationToolCall(_ context.Context, _ app.MainConversationToolCall, cipher, digest, rendered []byte, unknown bool) error {
	if unknown || len(cipher) == 0 || len(digest) != 32 || len(rendered) != 32 {
		return errors.New("invalid settlement")
	}
	s.settled++
	s.renderedDigest = append([]byte(nil), rendered...)
	return nil
}
func (*mainAgentWorkerToolStore) ValidateMainConversationToolDelivery(context.Context, app.MainConversationToolCall) error {
	return nil
}

func TestCloudDSHMainConversationExecutesToolAndContinuesModel(t *testing.T) {
	claim, value := coordinatorTestClaimAndContext()
	claim.ExecutionVersion = app.ConversationRouteExecutionVersionMainAgent
	claim.MainAgentSessionLeaseVersion = 1
	claim.MainAgentToolsEnabled = true
	identityValue := cloudDSHMainAgentIdentityForClaim(claim)
	base := cloudDSHMainConversationFrame{ContextRole: cloudDSHMainConversationRole, ConversationID: identityValue.ConversationID,
		OwnerID: identityValue.OwnerID, ActorID: identityValue.ActorID, AgentID: identityValue.AgentID, Generation: identityValue.Generation, SessionID: identityValue.SessionID}
	checkpoint := func(seq int64) cloudDSHMainConversationFrame {
		payload := []byte(`{"events":[]}`)
		digest := sha256.Sum256(payload)
		item := base
		item.Type = "checkpoint"
		item.ID = "checkpoint_" + string(rune('0'+seq))
		item.From = &seq
		item.Through = &seq
		item.Payload = string(payload)
		item.SHA256 = hex.EncodeToString(digest[:])
		return item
	}
	model := func(seq int64) cloudDSHMainConversationFrame {
		raw := json.RawMessage(`{"provider":"morde"}`)
		digest := sha256.Sum256(raw)
		item := base
		item.Type = "model"
		item.ID, _ = app.DSHConversationCoordinatorModelCallID(identityValue.ConversationID, claim.Message.ID, identityValue.SessionID, seq)
		item.Through = &seq
		item.Request = raw
		item.SHA256 = hex.EncodeToString(digest[:])
		return item
	}
	one, two := int64(1), int64(2)
	toolCall := base
	toolCall.Type = "tool_call"
	toolCall.ID = "ipc_1"
	toolCall.Through = &one
	toolCall.CallID = "search_1"
	toolCall.Name = "morde_web_search"
	toolCall.Arguments = json.RawMessage(`{"query":"public"}`)
	output := `{"action":"reply","task_id":"","question":"","reply":"Found a source."}`
	terminal := base
	terminal.Type = "main_conversation_settled"
	terminal.MessageID = claim.Message.ID
	terminal.AuthorizationVersion = claim.Authorization.Version
	terminal.Through = &two
	terminal.Result = output
	stream := &mainConversationRuntimeStub{frames: []cloudDSHMainConversationFrame{checkpoint(0), model(0), checkpoint(1), toolCall, checkpoint(2), model(2), terminal}}
	models := &mainAgentWorkerModels{coordinatorTestModels: &coordinatorTestModels{}, output: output}
	store := &mainAgentWorkerToolStore{}
	tool := &mainAgentWorkerTool{}
	sealer, err := app.NewSealer(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	tools, err := app.NewMainConversationToolBroker(store, sealer, tool)
	if err != nil {
		t.Fatal(err)
	}
	checkpoints, err := app.NewConversationMainAgentCheckpointService(&mainConversationCheckpointStoreStub{head: app.ConversationMainAgentCheckpointHead{Through: -1}}, sealer)
	if err != nil {
		t.Fatal(err)
	}
	coordinator := &CloudDSHConversationCoordinator{options: CloudDSHConversationCoordinatorOptions{Models: models, MainAgentCheckpoints: checkpoints, MainConversationTools: tools},
		mainRuntimes: &mainConversationRuntimeManagerStub{runtime: stream}}
	decision, err := coordinator.ClassifyConversationRoute(context.Background(), claim, value)
	if err != nil || decision.Action != app.ConversationRouteReply || decision.Reply != "Found a source." || models.calls != 2 || tool.calls != 1 || store.dispatched != 1 || store.settled != 1 {
		t.Fatalf("decision=%+v model=%d tool=%d dispatch=%d settle=%d err=%v", decision, models.calls, tool.calls, store.dispatched, store.settled, err)
	}
	var sentResult, sentToolDelta bool
	for _, frame := range stream.writes {
		if frame["type"] == "tool_result" && frame["call_id"] == "search_1" && frame["output"] == "Source: https://example.test" {
			sentResult = true
		}
		if frame["type"] == "model_chunk" {
			if chunk, ok := frame["chunk"].(map[string]any); ok && chunk["type"] == "tool-call-delta" {
				sentToolDelta = true
			}
		}
	}
	if !sentResult || !sentToolDelta {
		t.Fatalf("tool model or result IPC missing: %+v", stream.writes)
	}
	expectedRenderedDigest := sha256.Sum256([]byte("Source: https://example.test"))
	if !bytes.Equal(store.renderedDigest, expectedRenderedDigest[:]) {
		t.Fatalf("checkpoint rendered-result digest = %x, DSH tool_result output digest = %x", store.renderedDigest, expectedRenderedDigest)
	}
}

func TestCloudDSHMainConversationDeferredClarificationIsCheckpointedForDSH(t *testing.T) {
	claim, _ := coordinatorTestClaimAndContext()
	claim.ExecutionVersion = app.ConversationRouteExecutionVersionMainAgent
	claim.MainAgentSessionLeaseVersion = 1
	claim.MainAgentToolsEnabled = true
	identity := cloudDSHMainAgentIdentityForClaim(claim)
	sequence := int64(3)
	arguments := json.RawMessage(`{"question":"Which project should I use?"}`)
	call := app.ModelToolCall{CallID: "call_123", Name: "ask_user", Arguments: string(arguments)}
	requestHash, err := app.MainConversationToolRequestDigest(call)
	if err != nil {
		t.Fatal(err)
	}
	frame := cloudDSHMainConversationFrame{ID: "ipc_123", CallID: call.CallID, Name: call.Name,
		Through: &sequence, Arguments: arguments}
	gate := &app.AgentToolDeferredGate{RequestID: "r1234567", RequestVersion: 1, RequestKind: "clarification",
		TaskRevision: 0, StepID: cloudDSHMainConversationGateStepID, CallID: call.CallID, ToolName: call.Name,
		RequestHash: requestHash, OperationKey: app.AgentOperationKey(call.CallID)}
	result, err := cloudDSHMainConversationToolResultFrame(claim, identity, frame,
		app.AgentToolResult{Status: app.AgentToolDeferred, Output: "Please answer the question in this card.", DeferredGate: gate})
	if err != nil {
		t.Fatal(err)
	}
	if result["status"] != app.AgentToolDeferred || result["tool_name"] != call.Name ||
		result["request_id"] != gate.RequestID || result["request_version"] != gate.RequestVersion ||
		result["request_hash"] != hex.EncodeToString(requestHash) || result["task_revision"] != int64(0) ||
		result["step_id"] != cloudDSHMainConversationGateStepID {
		t.Fatalf("deferred tool result lost the gate identity: %#v", result)
	}
	marked, ok := result["output"].(string)
	parsed, humanOutput, parseErr := parseCloudDSHDeferredGateMarker(marked)
	if !ok || parseErr != nil || parsed.RequestID != gate.RequestID || humanOutput != "Please answer the question in this card." {
		t.Fatalf("deferred result marker = %#v, human=%q err=%v", parsed, humanOutput, parseErr)
	}
	expectedRendered, renderErr := app.RenderMainConversationToolResult(app.AgentToolResult{Status: app.AgentToolDeferred,
		Output: "Please answer the question in this card.", DeferredGate: gate})
	if renderErr != nil || marked != expectedRendered {
		t.Fatalf("DSH deferred checkpoint output differs from app rendering: equal=%t err=%v", marked == expectedRendered, renderErr)
	}
	gate.CallID = "call_other"
	if _, err := cloudDSHMainConversationToolResultFrame(claim, identity, frame,
		app.AgentToolResult{Status: app.AgentToolDeferred, DeferredGate: gate, Output: "Please answer the question in this card."}); err == nil {
		t.Fatal("deferred result with a different call ID was accepted")
	}
}

func TestCloudDSHMainConversationGateResolutionFrameIsBoundToCurrentTurn(t *testing.T) {
	claim, _ := coordinatorTestClaimAndContext()
	claim.ExecutionVersion = app.ConversationRouteExecutionVersionMainAgent
	claim.MainAgentSessionLeaseVersion = 1
	claim.MainAgentToolsEnabled = true
	identity := cloudDSHMainAgentIdentityForClaim(claim)
	hash := sha256.Sum256([]byte("ask_user request"))
	resolution := app.ConversationTurnGateResolution{RequestID: "r1234567", RequestVersion: 2,
		StateVersion: 2, RequestKind: "clarification", CallID: "call_123", ToolName: "ask_user",
		RequestHash: hash[:], OperationKey: app.AgentOperationKey("call_123"), Decision: "answered",
		ResultStatus: string(app.AgentToolSucceeded), Output: "Use project alpha."}
	frame, err := cloudDSHMainConversationGateResolutionFrame(claim, identity, resolution)
	if err != nil {
		t.Fatal(err)
	}
	if frame["context_role"] != cloudDSHMainConversationRole || frame["conversation_id"] != identity.ConversationID ||
		frame["message_id"] != claim.Message.ID || frame["authorization_version"] != claim.Authorization.Version ||
		frame["request_hash"] != hex.EncodeToString(hash[:]) || frame["task_revision"] != int64(0) ||
		frame["step_id"] != cloudDSHMainConversationGateStepID || frame["output"] != resolution.Output {
		t.Fatalf("gate resolution frame lost its turn/checkpoint fence: %#v", frame)
	}
	resolution.RequestKind = "approval"
	if _, err := cloudDSHMainConversationGateResolutionFrame(claim, identity, resolution); err == nil {
		t.Fatal("unsupported approval resolution was accepted for main conversation")
	}
}

func TestCloudDSHMainConversationRequiresCheckpointAckBeforeSettlingResolvedGate(t *testing.T) {
	claim, _ := coordinatorTestClaimAndContext()
	claim.ExecutionVersion = app.ConversationRouteExecutionVersionMainAgent
	claim.MainAgentSessionLeaseVersion = 1
	claim.MainAgentToolsEnabled = true
	identity := cloudDSHMainAgentIdentityForClaim(claim)
	digest := sha256.Sum256([]byte("resolution checkpoint"))
	through := int64(19)
	turn := &cloudDSHMainConversationTurn{
		checkpointDigests:      map[int64][]byte{through: digest[:]},
		gateResolutionVersions: map[string]int64{"r1234567": 2},
		gateResolutionAcks:     make(map[string]int64),
	}
	if turn.gateResolutionsCheckpointed() {
		t.Fatal("unacknowledged gate resolution was eligible to settle")
	}
	ack := cloudDSHMainConversationFrame{Type: "tool_gate_resolution_ack",
		ContextRole: cloudDSHMainConversationRole, ConversationID: identity.ConversationID,
		OwnerID: identity.OwnerID, ActorID: identity.ActorID, AgentID: identity.AgentID,
		Generation: identity.Generation, SessionID: identity.SessionID, MessageID: claim.Message.ID,
		AuthorizationVersion: claim.Authorization.Version, RequestID: "r1234567", StateVersion: 2,
		Through: &through, CheckpointDigest: hex.EncodeToString(digest[:])}

	badVersion := ack
	badVersion.StateVersion++
	if err := turn.acceptGateResolutionAck(claim, identity, badVersion); err == nil || turn.gateResolutionsCheckpointed() {
		t.Fatal("gate ACK with a changed state version was accepted")
	}
	badDigest := ack
	wrongDigest := sha256.Sum256([]byte("different checkpoint"))
	badDigest.CheckpointDigest = hex.EncodeToString(wrongDigest[:])
	if err := turn.acceptGateResolutionAck(claim, identity, badDigest); err == nil || turn.gateResolutionsCheckpointed() {
		t.Fatal("gate ACK with a different checkpoint was accepted")
	}
	if err := turn.acceptGateResolutionAck(claim, identity, ack); err != nil || !turn.gateResolutionsCheckpointed() ||
		turn.gateResolutionAcks["r1234567"] != 2 {
		t.Fatalf("exact gate ACK did not fence settlement: err=%v, ack=%v", err, turn.gateResolutionAcks)
	}
	if err := turn.acceptGateResolutionAck(claim, identity, ack); err != nil {
		t.Fatalf("exact duplicate gate ACK was not idempotent: %v", err)
	}
	unsolicited := ack
	unsolicited.RequestID = "r7654321"
	if err := turn.acceptGateResolutionAck(claim, identity, unsolicited); err == nil {
		t.Fatal("ACK for an unsent gate resolution was accepted")
	}
}
