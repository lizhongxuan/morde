package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"morde/server/internal/domain"
)

// MainConversationTool is an explicitly registered, server-authorized Turn
// tool. Implementations must revalidate their own narrower authorization.
// The broker owns the durable dispatch receipt and never invents a Task.
type MainConversationTool interface {
	Definition() AgentToolDefinition
	Execute(context.Context, ConversationRouteClaim, ModelToolCall) (AgentToolResult, error)
}

// MainConversationRecoverableTool may reconstruct an already committed
// internal operation. Recover must only read the original operation and must
// never dispatch it again. External web requests do not implement this.
type MainConversationRecoverableTool interface {
	Recover(context.Context, ConversationRouteClaim, ModelToolCall) (AgentToolResult, bool, error)
}

// ErrMainAgentDispatchClosed proves that this call never passed the handoff
// dispatch fence. It is safe to report a known non-dispatch to the model.
var ErrMainAgentDispatchClosed = errors.New("main Agent dispatch is closed")

// ErrMainAgentToolDenied is returned only before dispatch, after the current
// route was validated but the caller lacks the tool's required scope.
var ErrMainAgentToolDenied = errors.New("main Agent tool is not authorized")

// MainConversationToolCall is bound to the accepted message and the DSH
// checkpoint observed by the Worker, not to caller-supplied account fields.
type MainConversationToolCall struct {
	Claim                ConversationRouteClaim
	Identity             ConversationMainAgentIdentity
	ThroughSequence      int64
	ModelCallID          string
	Call                 ModelToolCall
	RequestDigest        []byte
	DispatchLeaseOwner   string
	DispatchLeaseVersion int64
}

type MainConversationToolRecord struct {
	State                string
	ModelCallID          string
	Ciphertext           []byte
	Digest               []byte
	DispatchLeaseOwner   string
	DispatchLeaseVersion int64
}

// The store must lock the route for prepare and dispatch, revalidate the
// original authorization, and match the model-issued call before dispatch.
// Settlement remains possible after handoff or lease loss for reconciliation.
type MainConversationToolStore interface {
	PrepareMainConversationToolCall(context.Context, MainConversationToolCall) (MainConversationToolRecord, error)
	BeginMainConversationToolCall(context.Context, MainConversationToolCall) error
	SettleMainConversationToolCall(context.Context, MainConversationToolCall, []byte, []byte, []byte, bool) error
	ValidateMainConversationToolDelivery(context.Context, MainConversationToolCall) error
}

type MainConversationToolBroker struct {
	store  MainConversationToolStore
	sealer *Sealer
	tools  map[string]MainConversationTool
	order  []string
}

func NewMainConversationToolBroker(store MainConversationToolStore, sealer *Sealer, tools ...MainConversationTool) (*MainConversationToolBroker, error) {
	if store == nil || sealer == nil {
		return nil, errors.New("main conversation tool storage and encryption are required")
	}
	b := &MainConversationToolBroker{store: store, sealer: sealer, tools: make(map[string]MainConversationTool)}
	for _, tool := range tools {
		if tool == nil {
			return nil, errors.New("main conversation tool is nil")
		}
		definition := tool.Definition()
		name := definition.ModelTool.Name
		if !ValidDSHModelToolCallID(name) || len(definition.ModelTool.Parameters) == 0 ||
			!validAgentJSONObject(definition.ModelTool.Parameters, maxAgentToolArgsBytes) || b.tools[name] != nil {
			return nil, errors.New("main conversation tool definition is invalid or duplicated")
		}
		b.tools[name] = tool
		b.order = append(b.order, name)
	}
	return b, nil
}

func (b *MainConversationToolBroker) Definitions() []AgentToolDefinition {
	if b == nil {
		return nil
	}
	definitions := make([]AgentToolDefinition, 0, len(b.order))
	for _, name := range b.order {
		definition := b.tools[name].Definition()
		definition.ModelTool.Parameters = append(json.RawMessage(nil), definition.ModelTool.Parameters...)
		definitions = append(definitions, definition)
	}
	return definitions
}

// MainConversationToolRequestDigest uses canonical JSON so a provider's
// equivalent object and the runtime's object serialization have the same
// identity. Duplicate JSON keys and malformed objects are rejected first.
func MainConversationToolRequestDigest(call ModelToolCall) ([]byte, error) {
	if !ValidDSHModelToolCallID(call.CallID) || !ValidDSHModelToolCallID(call.Name) ||
		!validAgentJSONObject([]byte(call.Arguments), maxAgentToolArgsBytes) {
		return nil, domain.InvalidArgument("tool_call", "main conversation tool call is invalid")
	}
	var arguments any
	if err := json.Unmarshal([]byte(call.Arguments), &arguments); err != nil {
		return nil, domain.InvalidArgument("tool_call", "main conversation tool arguments are invalid")
	}
	encoded, err := json.Marshal(struct {
		Name      string `json:"name"`
		Arguments any    `json:"arguments"`
	}{call.Name, arguments})
	if err != nil {
		return nil, domain.InvalidArgument("tool_call", "main conversation tool arguments are invalid")
	}
	digest := sha256.Sum256(encoded)
	return digest[:], nil
}

func mainConversationToolAAD(call MainConversationToolCall) ([]byte, error) {
	return json.Marshal(struct {
		Purpose, Service, Owner, Actor, Conversation, Message, Session, CallID, Name, ModelCallID string
		Authorization                                                                             int64
		Digest                                                                                    []byte
	}{"main-conversation-tool-v1", call.Identity.ServiceInstanceID, call.Identity.OwnerID, call.Identity.ActorID,
		call.Identity.ConversationID, call.Claim.Message.ID, call.Identity.SessionID, call.Call.CallID,
		call.Call.Name, call.ModelCallID, call.Claim.Authorization.Version, call.RequestDigest})
}

// OpenMainConversationToolResult verifies a persisted encrypted result in its
// original message/session/call scope. A caller still has to check current
// authorization and a matching committed checkpoint before using it.
func OpenMainConversationToolResult(sealer *Sealer, call MainConversationToolCall, record MainConversationToolRecord) (AgentToolResult, error) {
	if sealer == nil || record.State != "settled" || record.ModelCallID != call.ModelCallID ||
		!ValidDSHModelToolCallID(call.ModelCallID) || len(call.RequestDigest) != sha256.Size || len(record.Digest) != sha256.Size {
		return AgentToolResult{}, domain.NewError(domain.CodeInvalidState, "saved tool result is unavailable")
	}
	aad, err := mainConversationToolAAD(call)
	if err != nil {
		return AgentToolResult{}, err
	}
	plain, err := sealer.OpenWithAAD(record.Ciphertext, aad)
	if err != nil {
		return AgentToolResult{}, domain.NewError(domain.CodeInvalidState, "saved tool result is unavailable")
	}
	sum := sha256.Sum256(plain)
	var result AgentToolResult
	if !bytes.Equal(sum[:], record.Digest) || json.Unmarshal(plain, &result) != nil || !validMainConversationToolResult(result) {
		return AgentToolResult{}, domain.NewError(domain.CodeInvalidState, "saved tool result is invalid")
	}
	return result, nil
}

func (b *MainConversationToolBroker) Execute(ctx context.Context, call MainConversationToolCall) (AgentToolResult, error) {
	if b == nil || ctx == nil || ValidateConversationMainAgentIdentity(call.Claim, call.Identity) != nil ||
		call.ThroughSequence < 0 || call.ThroughSequence > 1<<53-1 ||
		(call.ModelCallID != "" && !ValidDSHModelToolCallID(call.ModelCallID)) {
		return AgentToolResult{}, domain.InvalidArgument("tool_call", "main conversation tool identity is invalid")
	}
	tool := b.tools[call.Call.Name]
	if tool == nil {
		return AgentToolResult{}, domain.NewError(domain.CodeForbidden, "main conversation tool is not available")
	}
	digest, err := MainConversationToolRequestDigest(call.Call)
	if err != nil {
		return AgentToolResult{}, err
	}
	call.RequestDigest = digest
	record, err := b.store.PrepareMainConversationToolCall(ctx, call)
	if err != nil {
		return AgentToolResult{}, err
	}
	if !ValidDSHModelToolCallID(record.ModelCallID) || (call.ModelCallID != "" && call.ModelCallID != record.ModelCallID) {
		return AgentToolResult{}, domain.NewError(domain.CodeConflict, "tool model identity is inconsistent")
	}
	call.ModelCallID = record.ModelCallID
	aad, err := mainConversationToolAAD(call)
	if err != nil {
		return AgentToolResult{}, err
	}
	if record.State == "settled" {
		result, openErr := OpenMainConversationToolResult(b.sealer, call, record)
		if openErr != nil {
			return AgentToolResult{}, openErr
		}
		if err := b.store.ValidateMainConversationToolDelivery(ctx, call); err != nil {
			if errors.Is(err, ErrMainAgentToolDenied) {
				return AgentToolResult{}, domain.NewError(domain.CodeForbidden, "tool result delivery authorization changed")
			}
			return AgentToolResult{}, err
		}
		return result, nil
	}
	var result AgentToolResult
	var runErr error
	if record.State == "dispatched" || record.State == "unknown" {
		recoverable, ok := tool.(MainConversationRecoverableTool)
		if !ok || record.DispatchLeaseOwner == "" || record.DispatchLeaseVersion < 1 {
			return AgentToolResult{Status: AgentToolFailed, Output: "The tool result is unconfirmed; do not repeat the same operation until it is reconciled."}, nil
		}
		var found bool
		result, found, runErr = recoverable.Recover(ctx, call.Claim, call.Call)
		if runErr != nil || !found || !validMainConversationToolResult(result) {
			return AgentToolResult{Status: AgentToolFailed, Output: "The tool result is unconfirmed; do not repeat the same operation until it is reconciled."}, nil
		}
		call.DispatchLeaseOwner, call.DispatchLeaseVersion = record.DispatchLeaseOwner, record.DispatchLeaseVersion
	} else {
		if record.State != "prepared" {
			return AgentToolResult{}, domain.NewError(domain.CodeInvalidState, "tool dispatch state is invalid")
		}
		if err := b.store.BeginMainConversationToolCall(ctx, call); err != nil {
			return AgentToolResult{}, err
		}
		call.DispatchLeaseOwner, call.DispatchLeaseVersion = call.Claim.LeaseOwner, call.Claim.LeaseVersion
		result, runErr = tool.Execute(ctx, call.Claim, call.Call)
	}
	unknown := runErr != nil || result.Status == AgentToolUnknown || !validMainConversationToolResult(result)
	unknownMessage := "The tool result is unconfirmed; do not repeat the same operation until it is reconciled."
	if runErr == nil && result.Status == AgentToolUnknown && utf8.ValidString(result.Output) &&
		len(result.Output) > 0 && len(result.Output) <= 512 && !strings.ContainsRune(result.Output, '\x00') {
		unknownMessage = result.Output
	}
	var ciphertext, resultDigest, renderedDigest []byte
	if !unknown {
		plain, marshalErr := json.Marshal(result)
		if marshalErr != nil {
			return AgentToolResult{}, errors.New("tool result could not be encoded")
		}
		sum := sha256.Sum256(plain)
		resultDigest = sum[:]
		rendered := result.Output
		if result.Status == AgentToolFailed {
			rendered = "Tool failed: " + rendered
		}
		renderedSum := sha256.Sum256([]byte(rendered))
		renderedDigest = renderedSum[:]
		ciphertext, err = b.sealer.SealWithAAD(plain, aad)
		if err != nil {
			return AgentToolResult{}, errors.New("tool result could not be encrypted")
		}
	}
	settleCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), agentPersistenceTimeout)
	defer cancel()
	if err := b.store.SettleMainConversationToolCall(settleCtx, call, ciphertext, resultDigest, renderedDigest, unknown); err != nil {
		return AgentToolResult{}, fmt.Errorf("settle main conversation tool call: %w", err)
	}
	if err := b.store.ValidateMainConversationToolDelivery(ctx, call); err != nil {
		if errors.Is(err, ErrMainAgentToolDenied) {
			return AgentToolResult{}, domain.NewError(domain.CodeForbidden, "tool result delivery authorization changed")
		}
		return AgentToolResult{}, err
	}
	if unknown {
		return AgentToolResult{Status: AgentToolFailed, Output: unknownMessage}, nil
	}
	return result, nil
}

func validMainConversationToolResult(result AgentToolResult) bool {
	return (result.Status == AgentToolSucceeded || result.Status == AgentToolFailed) &&
		utf8.ValidString(result.Output) && len(result.Output) <= 1<<20 && !strings.ContainsRune(result.Output, '\x00') &&
		len(result.Images) == 0 && len(result.SupersedingMessages) == 0 && result.DeferredGate == nil &&
		result.ExternalID == "" && result.WaitingReason == "" && !result.TerminalForAttempt
}
