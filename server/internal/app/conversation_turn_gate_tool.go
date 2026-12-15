package app

import (
	"context"
	"errors"

	"morde/server/internal/domain/identity"
)

const mainConversationTurnGateStepID = "s0000000"

type mainConversationAskUserTool struct {
	gates *ConversationTurnGateService
}

// NewMainConversationAskUserTool registers a durable ask_user tool for an
// ordinary main-Agent Turn. It only creates a clarification request; it does
// not create a Task or execute an external action.
func NewMainConversationAskUserTool(gates *ConversationTurnGateService) (MainConversationTool, error) {
	if gates == nil {
		return nil, errors.New("main conversation Turn requests are unavailable")
	}
	return &mainConversationAskUserTool{gates: gates}, nil
}

func (*mainConversationAskUserTool) Definition() AgentToolDefinition {
	definition := agentAskUserTool
	definition.ModelTool.Description = "Ask the user for one missing detail needed to continue this conversation. Use alone; the original turn pauses until the user answers."
	definition.RequiredScope = identity.ScopeTaskSubmit
	return definition
}

func (tool *mainConversationAskUserTool) Execute(context.Context, ConversationRouteClaim, ModelToolCall) (AgentToolResult, error) {
	return AgentToolResult{Status: AgentToolFailed, Output: "This clarification request is unavailable for the current turn."}, nil
}

func (tool *mainConversationAskUserTool) ExecuteMainConversationTool(ctx context.Context,
	call MainConversationToolCall) (AgentToolResult, error) {
	gate, _, err := tool.gates.Prepare(ctx, call, nil)
	if err != nil {
		return AgentToolResult{Status: AgentToolFailed, Output: "I could not create the clarification request. Please ask the user directly or continue only with information already available."}, nil
	}
	return mainConversationDeferredClarification(gate), nil
}

func (tool *mainConversationAskUserTool) RecoverMainConversationTool(ctx context.Context,
	call MainConversationToolCall) (AgentToolResult, bool, error) {
	result, err := tool.ExecuteMainConversationTool(ctx, call)
	return result, err == nil && result.Status == AgentToolDeferred, err
}

func mainConversationDeferredClarification(gate ConversationTurnGate) AgentToolResult {
	return AgentToolResult{Status: AgentToolDeferred,
		Output: "This conversation is waiting for the user's answer. Continue only with independent information already available.",
		DeferredGate: &AgentToolDeferredGate{RequestID: gate.ID, RequestVersion: gate.Version,
			RequestKind: "clarification", TaskRevision: 0, StepID: mainConversationTurnGateStepID,
			CallID: gate.CallID, ToolName: gate.ToolName, RequestHash: append([]byte(nil), gate.RequestDigest...),
			OperationKey: AgentOperationKey(gate.CallID)}}
}
