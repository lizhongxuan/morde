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
	dispatched int
	settled    int
}

func (*mainAgentWorkerToolStore) PrepareMainConversationToolCall(context.Context, app.MainConversationToolCall) (app.MainConversationToolRecord, error) {
	return app.MainConversationToolRecord{State: "prepared", ModelCallID: "model_call_1"}, nil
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
}
