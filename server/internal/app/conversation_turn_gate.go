package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
)

// ConversationTurnGate is an exact user request attached to one accepted
// Turn and one prepared DSH tool call. A gate is evidence, not an execution
// permit; a future dispatcher must independently reauthorize its target.
type ConversationTurnGate struct {
	ID, ServiceInstanceID, OwnerID, ActorID, ConversationID, ProjectID, MessageID string
	SessionID, CallID, ModelCallID, ToolName                                      string
	RequestDigest, AuthorizationDigest, RouteInputDigest, CheckpointDigest        []byte
	AuthorizationVersion, ActorExecutionEpoch, CheckpointThrough, Version         int64
	Kind, Status, Question                                                        string
	Approval                                                                      AgentApprovalRequest
	Host                                                                          ConversationTurnGateHost
	ExpiresAt, RespondedAt                                                        *time.Time
	ResponseCiphertext, ResponseDigest                                            []byte
}

// ConversationTurnGateHost is captured by the Store from current authorized
// Host state, never from model-supplied arguments.
type ConversationTurnGateHost struct {
	ID, OwnerID, RuntimeInstanceID, MemberGrantVersion     string
	RuntimeGeneration, ControlVersion, OwnerExecutionEpoch int64
	ProjectResourceVersion                                 int64
}

type ConversationTurnGateCreate struct {
	Call      MainConversationToolCall
	ID        string
	Kind      string
	Question  string
	Approval  AgentApprovalRequest
	ExpiresAt *time.Time
}

type ConversationTurnGateResponse struct {
	ConversationID, MessageID, GateID, IdempotencyKey string
	Version                                           int64
	Decision                                          task.PendingDecision
	Answer                                            string
}

type StoredConversationTurnGateResponse struct {
	Principal                         identity.Principal
	ConversationID, MessageID, GateID string
	Version                           int64
	Decision                          task.PendingDecision
	Ciphertext, Digest                []byte
	Idempotency                       IdempotencyRecord
}

type ConversationTurnGateResolution struct {
	RequestID, RequestKind, CallID, ToolName string
	OperationKey, OperationID, Decision      string
	ResultStatus, Output                     string
	RequestVersion, StateVersion             int64
	RequestHash                              []byte
}

// ConversationTurnGateStore must serialize each response with the original
// conversation, gate, current authorization and target. ReadResolved must
// revalidate those facts under the new Turn and session leases.
type ConversationTurnGateStore interface {
	ListPendingConversationTurnGates(context.Context, identity.Principal, string, string) ([]ConversationTurnGate, error)
	PendingConversationTurnGateQuestion(context.Context, ConversationRouteClaim) (string, bool, error)
	CreateConversationTurnGate(context.Context, ConversationTurnGateCreate) (ConversationTurnGate, bool, error)
	RespondConversationTurnGate(context.Context, StoredConversationTurnGateResponse) (ConversationTurnGate, bool, error)
	ReadResolvedConversationTurnGate(context.Context, MainConversationToolCall) (ConversationTurnGate, error)
	ListResolvedConversationTurnGates(context.Context, ConversationRouteClaim) ([]ConversationTurnGate, error)
}

type ConversationTurnGateService struct {
	store  ConversationTurnGateStore
	sealer *Sealer
}

func NewConversationTurnGateService(store ConversationTurnGateStore, sealer *Sealer) (*ConversationTurnGateService, error) {
	if store == nil || sealer == nil {
		return nil, domain.InvalidArgument("turn_gate", "Turn request dependencies are required")
	}
	return &ConversationTurnGateService{store: store, sealer: sealer}, nil
}

// ListPending returns only user-visible requests attached to this exact
// conversation message. The store rechecks current access and the original
// Turn fence before returning them.
func (s *ConversationTurnGateService) List(ctx context.Context, principal identity.Principal,
	conversationID, messageID string) ([]ConversationTurnGate, error) {
	if s == nil || ctx == nil || validateTaskPrincipal(principal) != nil ||
		(principal.Kind != identity.KindSession && principal.Kind != identity.KindClient) ||
		!principal.HasScope(identity.ScopeTaskControl) || !domain.ValidConversationID(conversationID) || !domain.ValidMessageID(messageID) {
		return nil, domain.InvalidArgument("turn_gate", "Turn request identity is invalid")
	}
	values, err := s.store.ListPendingConversationTurnGates(ctx, principal, conversationID, messageID)
	if err != nil {
		return nil, err
	}
	for index := range values {
		values[index].ResponseCiphertext, values[index].ResponseDigest = nil, nil
		values[index].AuthorizationDigest, values[index].RouteInputDigest = nil, nil
		values[index].CheckpointDigest, values[index].RequestDigest = nil, nil
		values[index].Host = ConversationTurnGateHost{}
		values[index].ServiceInstanceID, values[index].OwnerID, values[index].ActorID = "", "", ""
		values[index].ProjectID, values[index].SessionID, values[index].CallID = "", "", ""
		values[index].ModelCallID, values[index].ToolName = "", ""
		values[index].AuthorizationVersion, values[index].ActorExecutionEpoch, values[index].CheckpointThrough = 0, 0, 0
	}
	return values, nil
}

// PendingQuestionForClaim keeps a settled DSH turn from publishing a final
// reply while its ask_user request is still waiting for the user.
func (s *ConversationTurnGateService) PendingQuestionForClaim(ctx context.Context,
	claim ConversationRouteClaim) (string, bool, error) {
	if s == nil || ctx == nil || ValidateConversationMainAgentIdentity(claim, ConversationMainAgentIdentityForClaim(claim)) != nil ||
		!claim.MainAgentToolsEnabled {
		return "", false, domain.InvalidArgument("turn_gate", "Turn request identity is invalid")
	}
	return s.store.PendingConversationTurnGateQuestion(ctx, claim)
}

// ResolutionsForClaim returns checkpoint-bound clarification results for the
// original main conversation Turn. The worker supplies the DSH identity fields
// and sends each resolution through the Runtime's durable gate protocol.
func (s *ConversationTurnGateService) ResolutionsForClaim(ctx context.Context,
	claim ConversationRouteClaim) ([]ConversationTurnGateResolution, error) {
	identity := ConversationMainAgentIdentityForClaim(claim)
	if s == nil || ctx == nil || ValidateConversationMainAgentIdentity(claim, identity) != nil || !claim.MainAgentToolsEnabled {
		return nil, domain.InvalidArgument("turn_gate", "Turn resolution identity is invalid")
	}
	gates, err := s.store.ListResolvedConversationTurnGates(ctx, claim)
	if err != nil {
		return nil, err
	}
	values := make([]ConversationTurnGateResolution, 0, len(gates))
	for _, gate := range gates {
		if gate.Kind != "clarification" || gate.Status != string(task.ClarificationAnswered) ||
			gate.MessageID != claim.Message.ID || gate.SessionID != identity.SessionID ||
			gate.AuthorizationVersion != claim.Authorization.Version || len(gate.RequestDigest) != sha256.Size ||
			len(gate.ResponseCiphertext) == 0 || len(gate.ResponseDigest) != sha256.Size {
			return nil, domain.NewError(domain.CodeConflict, "Turn clarification no longer matches the resumed request")
		}
		aad, err := conversationTurnGateAnswerAAD(gate.ConversationID, gate.MessageID, gate.ID, gate.Version)
		if err != nil {
			return nil, err
		}
		plain, err := s.sealer.OpenWithAAD(gate.ResponseCiphertext, aad)
		if err != nil || len(plain) == 0 || len(plain) > 65536 || !utf8.Valid(plain) {
			return nil, domain.NewError(domain.CodeInvalidState, "Turn clarification answer is unavailable")
		}
		digest := sha256.Sum256(plain)
		if !bytes.Equal(digest[:], gate.ResponseDigest) {
			return nil, domain.NewError(domain.CodeInvalidState, "Turn clarification answer is invalid")
		}
		values = append(values, ConversationTurnGateResolution{RequestID: gate.ID, RequestVersion: gate.Version,
			RequestKind: gate.Kind, CallID: gate.CallID, ToolName: gate.ToolName,
			RequestHash: append([]byte(nil), gate.RequestDigest...), OperationKey: AgentOperationKey(gate.CallID),
			Decision: "answered", ResultStatus: string(AgentToolSucceeded), Output: string(plain), StateVersion: gate.Version})
	}
	return values, nil
}

// Prepare supports an ordinary clarification and a deliberately narrow Host
// desktop approval. Other target types remain unavailable until their own
// server-side target, operation and recovery contracts are implemented.
// This method does not dispatch or finish the tool call.
func (s *ConversationTurnGateService) Prepare(ctx context.Context, call MainConversationToolCall, expiresAt *time.Time) (ConversationTurnGate, bool, error) {
	if s == nil || ctx == nil || ValidateConversationMainAgentIdentity(call.Claim, call.Identity) != nil ||
		!call.Claim.MainAgentToolsEnabled || !ValidDSHModelToolCallID(call.ModelCallID) {
		return ConversationTurnGate{}, false, domain.InvalidArgument("turn_gate", "Turn tool identity is invalid")
	}
	digest, err := MainConversationToolRequestDigest(call.Call)
	if err != nil {
		return ConversationTurnGate{}, false, err
	}
	if len(call.RequestDigest) != 0 && !bytes.Equal(call.RequestDigest, digest) {
		return ConversationTurnGate{}, false, domain.NewError(domain.CodeConflict, "Turn tool request digest changed")
	}
	call.RequestDigest = digest
	id, err := domain.NewPendingRequestID()
	if err != nil {
		return ConversationTurnGate{}, false, err
	}
	command := ConversationTurnGateCreate{Call: call, ID: id}
	if expiresAt != nil {
		expiry := expiresAt.UTC().Truncate(time.Microsecond)
		if !expiry.After(time.Now()) {
			return ConversationTurnGate{}, false, domain.InvalidArgument("expires_at", "Turn request expiry is invalid")
		}
		command.ExpiresAt = &expiry
	}
	switch call.Call.Name {
	case agentAskUserToolName:
		var request struct {
			Question string `json:"question"`
		}
		if decodeStrictRuntimeResult([]byte(call.Call.Arguments), &request) != nil || !validAgentClarificationQuestion(request.Question) {
			return ConversationTurnGate{}, false, domain.InvalidArgument("turn_gate", "clarification question is invalid")
		}
		command.Kind, command.Question = "clarification", request.Question
	case runtimeToolDesktopClick, runtimeToolDesktopType, runtimeToolDesktopPressKey:
		mapping, ok := runtimeToolMappingByName(call.Call.Name)
		if !ok || mapping.scope != identity.ScopeComputerOperate || !domain.ValidHostID(call.Claim.Input.HostID) ||
			!validRuntimeToolArguments(mapping, json.RawMessage(call.Call.Arguments)) ||
			runtimeToolRisk(mapping.name, json.RawMessage(call.Call.Arguments)) != runtimeToolRiskSensitive {
			return ConversationTurnGate{}, false, domain.InvalidArgument("turn_gate", "Host approval target is invalid")
		}
		approval := runtimeToolApprovalRequest(mapping, json.RawMessage(call.Call.Arguments))
		approval.RejectionConsequence = "If you reject, this action is not performed."
		if _, ok := boundedApproval(approval); !ok {
			return ConversationTurnGate{}, false, domain.InvalidArgument("turn_gate", "Host approval description is invalid")
		}
		command.Kind, command.Approval = "approval", approval
	default:
		return ConversationTurnGate{}, false, domain.NewError(domain.CodeUnsupported, "this Turn request target is not supported")
	}
	if err := ValidateConversationTurnGateCreate(command); err != nil {
		return ConversationTurnGate{}, false, err
	}
	return s.store.CreateConversationTurnGate(ctx, command)
}

// ValidateConversationTurnGateCreate also protects direct Store callers: a
// display card must be derived from the actual issued tool arguments.
func ValidateConversationTurnGateCreate(command ConversationTurnGateCreate) error {
	call := command.Call
	if ValidateConversationMainAgentIdentity(call.Claim, call.Identity) != nil || !call.Claim.MainAgentToolsEnabled ||
		!domain.ValidPendingRequestID(command.ID) || !ValidDSHModelToolCallID(call.ModelCallID) ||
		call.ThroughSequence < 0 || call.ThroughSequence > 1<<53-1 {
		return domain.InvalidArgument("turn_gate", "Turn request identity is invalid")
	}
	digest, err := MainConversationToolRequestDigest(call.Call)
	if err != nil || !bytes.Equal(digest, call.RequestDigest) {
		return domain.NewError(domain.CodeConflict, "Turn tool request digest changed")
	}
	if command.ExpiresAt != nil && !command.ExpiresAt.After(time.Now()) {
		return domain.InvalidArgument("expires_at", "Turn request expiry is invalid")
	}
	switch call.Call.Name {
	case agentAskUserToolName:
		var question struct {
			Question string `json:"question"`
		}
		if command.Kind != "clarification" || command.Approval != (AgentApprovalRequest{}) ||
			decodeStrictRuntimeResult([]byte(call.Call.Arguments), &question) != nil ||
			!validAgentClarificationQuestion(question.Question) || question.Question != command.Question {
			return domain.InvalidArgument("turn_gate", "clarification does not match the tool call")
		}
	case runtimeToolDesktopClick, runtimeToolDesktopType, runtimeToolDesktopPressKey:
		mapping, ok := runtimeToolMappingByName(call.Call.Name)
		if !ok || command.Kind != "approval" || command.Question != "" || !domain.ValidHostID(call.Claim.Input.HostID) ||
			mapping.scope != identity.ScopeComputerOperate || !validRuntimeToolArguments(mapping, json.RawMessage(call.Call.Arguments)) ||
			runtimeToolRisk(mapping.name, json.RawMessage(call.Call.Arguments)) != runtimeToolRiskSensitive {
			return domain.InvalidArgument("turn_gate", "Host approval target is invalid")
		}
		approval := runtimeToolApprovalRequest(mapping, json.RawMessage(call.Call.Arguments))
		approval.RejectionConsequence = "If you reject, this action is not performed."
		if _, ok := boundedApproval(approval); !ok || approval != command.Approval {
			return domain.InvalidArgument("turn_gate", "Host approval does not match the tool call")
		}
	default:
		return domain.NewError(domain.CodeUnsupported, "this Turn request target is not supported")
	}
	return nil
}

// ValidateStoredConversationTurnGateResponse verifies the encrypted answer and
// the idempotency hash before a Store accepts a direct internal caller.
func ValidateStoredConversationTurnGateResponse(value StoredConversationTurnGateResponse, sealer *Sealer) error {
	if validateTaskPrincipal(value.Principal) != nil ||
		(value.Principal.Kind != identity.KindSession && value.Principal.Kind != identity.KindClient) ||
		!value.Principal.HasScope(identity.ScopeTaskControl) || !domain.ValidConversationID(value.ConversationID) ||
		!domain.ValidMessageID(value.MessageID) || !domain.ValidPendingRequestID(value.GateID) || value.Version < 1 ||
		value.Idempotency.OwnerID != value.Principal.UserID || value.Idempotency.Operation != "conversation.turn_gate.respond" ||
		value.Idempotency.ResourceID != value.MessageID || value.Idempotency.RelatedID != value.GateID ||
		validateIdempotencyKey(value.Idempotency.Key) != nil {
		return domain.InvalidArgument("turn_gate", "Turn response identity is invalid")
	}
	hasDecision := value.Decision == task.PendingDecisionApprove || value.Decision == task.PendingDecisionReject
	var answer string
	if value.Decision != "" && !hasDecision {
		return domain.InvalidArgument("turn_gate", "Turn response decision is invalid")
	}
	if len(value.Ciphertext) != 0 {
		if hasDecision || sealer == nil || len(value.Digest) != sha256.Size {
			return domain.InvalidArgument("turn_gate", "Turn answer evidence is invalid")
		}
		aad, err := conversationTurnGateAnswerAAD(value.ConversationID, value.MessageID, value.GateID, value.Version)
		if err != nil {
			return err
		}
		plain, err := sealer.OpenWithAAD(value.Ciphertext, aad)
		if err != nil || len(plain) == 0 || len(plain) > 65536 || !utf8.Valid(plain) ||
			strings.TrimSpace(string(plain)) == "" || bytes.IndexByte(plain, 0) >= 0 {
			return domain.InvalidArgument("turn_gate", "Turn answer evidence is invalid")
		}
		digest := sha256.Sum256(plain)
		if !bytes.Equal(value.Digest, digest[:]) {
			return domain.InvalidArgument("turn_gate", "Turn answer digest is invalid")
		}
		answer = string(plain)
	} else if !hasDecision || len(value.Digest) != 0 {
		return domain.InvalidArgument("turn_gate", "Turn response is invalid")
	}
	expected, err := idempotencyRecord(value.Principal.UserID, "conversation.turn_gate.respond", value.Idempotency.Key, struct {
		ConversationID, MessageID, GateID string
		Version                           int64
		Decision                          task.PendingDecision
		Answer                            string
	}{value.ConversationID, value.MessageID, value.GateID, value.Version, value.Decision, answer}, value.MessageID, value.GateID)
	if err != nil || !bytes.Equal(expected.RequestHash, value.Idempotency.RequestHash) {
		return domain.InvalidArgument("turn_gate", "Turn response idempotency digest is invalid")
	}
	return nil
}

func conversationTurnGateAnswerAAD(conversationID, messageID, gateID string, version int64) ([]byte, error) {
	return json.Marshal(struct {
		Purpose, ConversationID, MessageID, GateID string
		Version                                    int64
	}{"conversation-turn-gate-answer-v1", conversationID, messageID, gateID, version})
}

// Respond only records a decision or answer. It does not start the Turn or
// authorize an external operation, and is safe to retry with the same key.
func (s *ConversationTurnGateService) Respond(ctx context.Context, principal identity.Principal, response ConversationTurnGateResponse) (ConversationTurnGate, bool, error) {
	if s == nil || ctx == nil || validateTaskPrincipal(principal) != nil ||
		(principal.Kind != identity.KindSession && principal.Kind != identity.KindClient) ||
		!principal.HasScope(identity.ScopeTaskControl) || !domain.ValidConversationID(response.ConversationID) ||
		!domain.ValidMessageID(response.MessageID) || !domain.ValidPendingRequestID(response.GateID) || response.Version < 1 {
		return ConversationTurnGate{}, false, domain.InvalidArgument("turn_gate", "Turn response identity is invalid")
	}
	if err := validateIdempotencyKey(response.IdempotencyKey); err != nil {
		return ConversationTurnGate{}, false, err
	}
	hasAnswer := response.Answer != ""
	hasDecision := response.Decision == task.PendingDecisionApprove || response.Decision == task.PendingDecisionReject
	if hasAnswer == hasDecision || (response.Decision != "" && !hasDecision) ||
		(hasAnswer && (!utf8.ValidString(response.Answer) || strings.TrimSpace(response.Answer) == "" ||
			strings.ContainsRune(response.Answer, '\x00') || len(response.Answer) > 65536)) {
		return ConversationTurnGate{}, false, domain.InvalidArgument("turn_gate", "Turn response must contain one valid decision or answer")
	}
	record, err := idempotencyRecord(principal.UserID, "conversation.turn_gate.respond", response.IdempotencyKey, struct {
		ConversationID, MessageID, GateID string
		Version                           int64
		Decision                          task.PendingDecision
		Answer                            string
	}{response.ConversationID, response.MessageID, response.GateID, response.Version, response.Decision, response.Answer}, response.MessageID, response.GateID)
	if err != nil {
		return ConversationTurnGate{}, false, err
	}
	stored := StoredConversationTurnGateResponse{Principal: principal, ConversationID: response.ConversationID,
		MessageID: response.MessageID, GateID: response.GateID, Version: response.Version, Decision: response.Decision, Idempotency: record}
	if hasAnswer {
		aad, err := conversationTurnGateAnswerAAD(response.ConversationID, response.MessageID, response.GateID, response.Version)
		if err != nil {
			return ConversationTurnGate{}, false, err
		}
		stored.Ciphertext, err = s.sealer.SealWithAAD([]byte(response.Answer), aad)
		if err != nil {
			return ConversationTurnGate{}, false, errors.New("Turn answer could not be encrypted")
		}
		digest := sha256.Sum256([]byte(response.Answer))
		stored.Digest = digest[:]
	}
	gate, replayed, err := s.store.RespondConversationTurnGate(ctx, stored)
	gate.ResponseCiphertext, gate.ResponseDigest = nil, nil
	return gate, replayed, err
}

// ReadResolved is for the original leased Turn only; it returns the exact
// decision or decrypted answer, never permission to dispatch by itself.
func (s *ConversationTurnGateService) ReadResolved(ctx context.Context, call MainConversationToolCall) (ConversationTurnGate, string, error) {
	if s == nil || ctx == nil || ValidateConversationMainAgentIdentity(call.Claim, call.Identity) != nil {
		return ConversationTurnGate{}, "", domain.InvalidArgument("turn_gate", "Turn tool identity is invalid")
	}
	digest, err := MainConversationToolRequestDigest(call.Call)
	if err != nil || (len(call.RequestDigest) != 0 && !bytes.Equal(digest, call.RequestDigest)) {
		return ConversationTurnGate{}, "", domain.NewError(domain.CodeConflict, "Turn tool request digest changed")
	}
	call.RequestDigest = digest
	gate, err := s.store.ReadResolvedConversationTurnGate(ctx, call)
	if err != nil {
		return ConversationTurnGate{}, "", err
	}
	var answer string
	if gate.Status == string(task.ClarificationAnswered) {
		aad, err := conversationTurnGateAnswerAAD(gate.ConversationID, gate.MessageID, gate.ID, gate.Version)
		if err != nil {
			return ConversationTurnGate{}, "", err
		}
		plain, err := s.sealer.OpenWithAAD(gate.ResponseCiphertext, aad)
		if err != nil {
			return ConversationTurnGate{}, "", domain.NewError(domain.CodeInvalidState, "Turn answer cannot be decrypted")
		}
		digest := sha256.Sum256(plain)
		if !bytes.Equal(digest[:], gate.ResponseDigest) || !utf8.Valid(plain) {
			return ConversationTurnGate{}, "", domain.NewError(domain.CodeInvalidState, "Turn answer evidence is invalid")
		}
		answer = string(plain)
	}
	gate.ResponseCiphertext, gate.ResponseDigest = nil, nil
	return gate, answer, nil
}
