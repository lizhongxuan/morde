package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"unicode/utf8"

	"morde/server/internal/domain"
)

// MainConversationModelCall binds one DSH model request to the accepted
// message, original authorization and checkpoint sequence.
type MainConversationModelCall struct {
	Reservation     ModelCallReservation
	Identity        ConversationMainAgentIdentity
	ThroughSequence int64
}

type MainConversationModelRecord struct {
	State           string
	CallID          string
	ThroughSequence int64
	Ciphertext      []byte
	Digest          []byte
}

type MainConversationIssuedToolCall struct {
	CallID        string
	Name          string
	RequestDigest []byte
}

// The plain ModelResponse JSON intentionally omits provider and truncation
// control facts. The versioned envelope seals those facts alongside the text
// so a recovered call cannot promote an incomplete result to a final answer.
type mainConversationStoredResponse struct {
	Version               int           `json:"version"`
	Response              ModelResponse `json:"response"`
	ProviderReportedModel string        `json:"provider_reported_model,omitempty"`
	KnownTextTruncation   bool          `json:"known_text_truncation,omitempty"`
	ContinueOutputLimit   bool          `json:"continue_output_limit,omitempty"`
	TruncatedToolCall     bool          `json:"truncated_tool_call,omitempty"`
}

func validMainConversationModelResponse(response ModelResponse) bool {
	if response.KnownTextTruncation {
		return !response.ContinueTaskOutputLimit && !response.TruncatedToolCall && ValidTaskModelTextTruncation(response)
	}
	if response.ContinueTaskOutputLimit {
		return ValidTaskModelOutputLimitContinuation(response)
	}
	return !response.TruncatedToolCall && ValidDSHModelResponse(response)
}

func encodeMainConversationModelResponse(response ModelResponse, progressContractVersion int16) ([]byte, error) {
	if progressContractVersion == 0 {
		return json.Marshal(response)
	}
	if progressContractVersion != 1 || !validMainConversationModelResponse(response) {
		return nil, errors.New("main Agent model response contract is invalid")
	}
	return json.Marshal(mainConversationStoredResponse{Version: 1, Response: response,
		ProviderReportedModel: response.ProviderReportedModel, KnownTextTruncation: response.KnownTextTruncation,
		ContinueOutputLimit: response.ContinueTaskOutputLimit, TruncatedToolCall: response.TruncatedToolCall})
}

func decodeMainConversationModelResponse(plain []byte) (ModelResponse, error) {
	var probe struct {
		Version *int `json:"version"`
	}
	if json.Unmarshal(plain, &probe) != nil {
		return ModelResponse{}, errors.New("main Agent model response is invalid")
	}
	var response ModelResponse
	if probe.Version == nil {
		if json.Unmarshal(plain, &response) != nil || !ValidDSHModelResponse(response) {
			return ModelResponse{}, errors.New("legacy main Agent model response is invalid")
		}
		return response, nil
	}
	var stored mainConversationStoredResponse
	if *probe.Version != 1 || decodeStrictRuntimeResult(plain, &stored) != nil {
		return ModelResponse{}, errors.New("main Agent model response envelope is invalid")
	}
	response = stored.Response
	response.ProviderReportedModel = stored.ProviderReportedModel
	response.KnownTextTruncation = stored.KnownTextTruncation
	response.ContinueTaskOutputLimit = stored.ContinueOutputLimit
	response.TruncatedToolCall = stored.TruncatedToolCall
	if !validMainConversationModelResponse(response) {
		return ModelResponse{}, errors.New("main Agent model response is invalid")
	}
	return response, nil
}

// Implementations must reserve/settle the existing account and project
// ledgers in the same transaction as the main conversation receipt.
type MainConversationModelStore interface {
	PrepareMainConversationModelCall(context.Context, MainConversationModelCall, *ProjectModelReservation) (MainConversationModelRecord, error)
	BeginMainConversationModelCall(context.Context, MainConversationModelCall) error
	SettleMainConversationModelCall(context.Context, MainConversationModelCall, []byte, []byte, ModelUsage,
		[]MainConversationIssuedToolCall, *ConversationRouteDecision, bool) error
	ValidateMainConversationModelDelivery(context.Context, MainConversationModelCall) error
	RecoverMainConversationModelCall(context.Context, ConversationRouteClaim, ConversationRouteContext,
		ConversationMainAgentIdentity) (MainConversationModelRecord, error)
}

// MainConversationToolCapability preserves ordinary text replies for models
// that have no native tool calling while never downgrading an auth failure.
func (s *ModelGatewayService) MainConversationToolCapability(ctx context.Context, claim ConversationRouteClaim, modelID string) (bool, error) {
	if s == nil || ctx == nil || !domain.ValidUserID(claim.Message.ActorID) || !domain.ValidModelConnectionID(modelID) {
		return false, domain.InvalidArgument("model", "main Agent model identity is invalid")
	}
	_, err := s.models.ResolveGatewayEndpoint(ctx, claim.Message.ActorID, modelID, true, false)
	if err == nil {
		return true, nil
	}
	if domain.CodeOf(err) != domain.CodeUnsupported {
		return false, err
	}
	if _, err := s.models.ResolveGatewayEndpoint(ctx, claim.Message.ActorID, modelID, false, false); err != nil {
		return false, err
	}
	return false, nil
}

func mainConversationModelAAD(identity ConversationMainAgentIdentity, messageID, callID string, through int64) ([]byte, error) {
	return json.Marshal(struct {
		Purpose, Service, Owner, Actor, Conversation, Message, Session, CallID string
		Through                                                                int64
	}{"main-conversation-model-v1", identity.ServiceInstanceID, identity.OwnerID, identity.ActorID,
		identity.ConversationID, messageID, identity.SessionID, callID, through})
}

func openMainConversationModelResponse(sealer *Sealer, identity ConversationMainAgentIdentity, messageID string,
	record MainConversationModelRecord) (ModelResponse, error) {
	if sealer == nil || record.State != "settled" || !ValidDSHModelToolCallID(record.CallID) ||
		record.ThroughSequence < 0 || len(record.Digest) != sha256.Size {
		return ModelResponse{}, domain.NewError(domain.CodeInvalidState, "main Agent model result is unavailable")
	}
	aad, err := mainConversationModelAAD(identity, messageID, record.CallID, record.ThroughSequence)
	if err != nil {
		return ModelResponse{}, err
	}
	plain, err := sealer.OpenWithAAD(record.Ciphertext, aad)
	if err != nil {
		return ModelResponse{}, domain.NewError(domain.CodeInvalidState, "main Agent model result cannot be decrypted")
	}
	digest := sha256.Sum256(plain)
	response, decodeErr := decodeMainConversationModelResponse(plain)
	if !bytes.Equal(digest[:], record.Digest) || decodeErr != nil {
		return ModelResponse{}, domain.NewError(domain.CodeInvalidState, "main Agent model result is invalid")
	}
	return response, nil
}

// CompleteMainConversationModel supports multiple metered DSH calls per Turn.
// The Runtime may name only server-registered tools; schemas and descriptions
// used by the provider always come from the server's definitions.
func (s *ModelGatewayService) CompleteMainConversationModel(ctx context.Context, claim ConversationRouteClaim,
	value ConversationRouteContext, identity ConversationMainAgentIdentity, through int64, raw json.RawMessage,
	definitions []AgentToolDefinition) (ModelResponse, error) {
	store, ok := s.store.(MainConversationModelStore)
	if !ok || s.responseSealer == nil {
		return ModelResponse{}, domain.NewError(domain.CodeUnsupported, "main Agent model storage is unavailable")
	}
	if ctx == nil || ValidateConversationMainAgentIdentity(claim, identity) != nil ||
		!conversationRouteContextMatchesClaim(value, claim) || value.ActorID != claim.Message.ActorID ||
		value.ReferenceTaskID != claim.Input.ReferenceTaskID || !domain.ValidModelConnectionID(value.ModelID) ||
		through < 0 || through > 1<<53-1 || len(raw) == 0 || len(raw) > 1<<20 {
		return ModelResponse{}, domain.InvalidArgument("main_agent_model", "main Agent model request is invalid")
	}
	request, err := parseDSHModelRequest(ctx, ModelTaskFence{}, value.ModelID, raw, nil)
	if err != nil || len(request.Input) == 0 || len(request.Tools) != len(definitions) {
		return ModelResponse{}, domain.InvalidArgument("main_agent_model", "main Agent model request is invalid")
	}
	authorized := make(map[string]ModelTool, len(definitions))
	for _, definition := range definitions {
		tool := definition.ModelTool
		if !ValidDSHModelToolCallID(tool.Name) || authorized[tool.Name].Name != "" {
			return ModelResponse{}, domain.InvalidArgument("main_agent_model", "main Agent tool definitions are invalid")
		}
		authorized[tool.Name] = tool
	}
	seen := make(map[string]bool, len(request.Tools))
	for index, tool := range request.Tools {
		trusted, exists := authorized[tool.Name]
		if !exists || seen[tool.Name] {
			return ModelResponse{}, domain.NewError(domain.CodeForbidden, "model requested an unregistered tool")
		}
		seen[tool.Name] = true
		request.Tools[index] = trusted
	}
	if err := validateGatewayModelInput(request.Input, request.Tools); err != nil {
		return ModelResponse{}, domain.InvalidArgument("main_agent_model", "main Agent model input is invalid")
	}
	endpoint, err := s.models.ResolveGatewayEndpoint(ctx, value.ActorID, value.ModelID, len(request.Tools) != 0, false)
	if err != nil {
		return ModelResponse{}, err
	}
	request.JSONMode = false // Native tool calls and a JSON final answer share one DSH turn.
	request.DisableThinking = true
	s.applyGPT6LunaReasoning(endpoint.Endpoint, &request, true)
	contextWindow := 4096
	if endpoint.ContextWindowTokens != nil {
		contextWindow = *endpoint.ContextWindowTokens
	}
	if !ConversationRouteInputFitsContextWindow(request, contextWindow) {
		return ModelResponse{}, domain.NewError(domain.CodeResultTooLarge, "main Agent request exceeds the selected model window")
	}
	callID, err := DSHConversationCoordinatorModelCallID(identity.ConversationID, claim.Message.ID, identity.SessionID, through)
	if err != nil {
		return ModelResponse{}, err
	}
	rawDigest := sha256.Sum256(raw)
	digest, err := hashIdempotencyRequest(struct {
		Purpose, Service, Message, Conversation, Actor, Session, Model string
		Through, Authorization                                         int64
		RequestDigest                                                  []byte
		Tools                                                          []ModelTool
	}{"main-conversation-model-v1", claim.ServiceInstanceID, claim.Message.ID, claim.Message.ConversationID,
		claim.Message.ActorID, identity.SessionID, value.ModelID, through, claim.Authorization.Version, rawDigest[:], request.Tools})
	if err != nil {
		return ModelResponse{}, err
	}
	reserve := modelRequestInputTokenReservation(request) + int64(request.MaxOutputTokens)
	if reserve < 1 {
		return ModelResponse{}, domain.InvalidArgument("main_agent_model", "model reservation is invalid")
	}
	reservation := ModelCallReservation{Source: ModelCallRoute, Route: &ConversationRouteModelFence{Claim: claim, Context: value},
		ProjectID: claim.Input.ProjectID, PersonalModel: endpoint.Personal, OwnerID: value.ActorID,
		ModelID: value.ModelID, ProviderModel: endpoint.Endpoint.ModelID, ConnectionVersion: endpoint.Version,
		NeedsTools: len(request.Tools) != 0, CallID: callID, RequestDigest: digest, ReservedTokens: reserve,
		InteractiveModelCallReserve: s.interactiveModelCallReserve}
	call := MainConversationModelCall{Reservation: reservation, Identity: identity, ThroughSequence: through}
	prior, err := store.PrepareMainConversationModelCall(ctx, call, nil)
	if errors.Is(err, ErrRouteProjectReservationRequired) {
		projectReservation, rateErr := s.routeProjectReservation(ctx, reservation, request)
		if rateErr != nil {
			return ModelResponse{}, rateErr
		}
		prior, err = store.PrepareMainConversationModelCall(ctx, call, projectReservation)
	}
	if err != nil {
		return ModelResponse{}, err
	}
	if prior.State == "settled" {
		response, openErr := openMainConversationModelResponse(s.responseSealer, identity, claim.Message.ID, prior)
		if openErr != nil {
			return ModelResponse{}, openErr
		}
		if err := store.ValidateMainConversationModelDelivery(ctx, call); err != nil {
			return ModelResponse{}, err
		}
		return response, nil
	}
	if prior.State != "reserved" {
		return ModelResponse{}, domain.NewError(domain.CodeInvalidState, "main Agent model result is unconfirmed")
	}
	if err := store.BeginMainConversationModelCall(ctx, call); err != nil {
		return ModelResponse{}, err
	}
	request.Endpoint = endpoint.Endpoint
	dispatchCtx, cancel := context.WithTimeout(ctx, ModelCallTimeout)
	defer cancel()
	response, callErr := s.client.Complete(dispatchCtx, request)
	unknown := callErr != nil || !response.Usage.Known || response.Usage.InputTokens < 0 || response.Usage.OutputTokens < 0 ||
		response.Usage.InputTokens > math.MaxInt64-response.Usage.OutputTokens ||
		(!endpoint.Personal && response.Usage.InputTokens+response.Usage.OutputTokens > reserve)
	if !unknown && validateTaskModelResponse(request, response) != nil {
		switch {
		case claim.ProgressContractVersion == 1 && validTaskModelTruncatedTextProviderResponse(response):
			response.Reasoning, response.ReasoningSummary = "", ""
			response.KnownTextTruncation = true
		case claim.ProgressContractVersion == 1 && response.OutputLimitWithoutSideEffects &&
			response.Usage.OutputTokens == int64(request.MaxOutputTokens):
			response.Reasoning, response.ReasoningSummary = "", ""
			response.ContinueTaskOutputLimit = true
			unknown = !ValidTaskModelOutputLimitContinuation(response)
		default:
			unknown = true
		}
	}
	var ciphertext, responseDigest []byte
	var issued []MainConversationIssuedToolCall
	var decision *ConversationRouteDecision
	if !unknown {
		response.Reasoning, response.ReasoningSummary = "", ""
		for _, toolCall := range response.ToolCalls {
			toolDigest, digestErr := MainConversationToolRequestDigest(toolCall)
			if digestErr != nil {
				unknown = true
				break
			}
			issued = append(issued, MainConversationIssuedToolCall{CallID: toolCall.CallID, Name: toolCall.Name, RequestDigest: toolDigest})
		}
	}
	if !unknown {
		if len(response.ToolCalls) == 0 && response.StopReason == "stop" && claim.ProgressContractVersion == 0 {
			parsed := ParseMainConversationRouteDecisionForContext(response.Text, value)
			if !parsed.InvalidOutput {
				parsed.ModelOutput = response.Text
			}
			decision = &parsed
		}
		plain, marshalErr := encodeMainConversationModelResponse(response, claim.ProgressContractVersion)
		if marshalErr != nil || len(plain) > 1<<20 || !utf8.Valid(plain) {
			unknown = true
		} else {
			aad, aadErr := mainConversationModelAAD(identity, claim.Message.ID, callID, through)
			if aadErr != nil {
				return ModelResponse{}, aadErr
			}
			ciphertext, err = s.responseSealer.SealWithAAD(plain, aad)
			if err != nil {
				return ModelResponse{}, errors.New("main Agent model result could not be encrypted")
			}
			sum := sha256.Sum256(plain)
			responseDigest = sum[:]
		}
	}
	if unknown {
		ciphertext, responseDigest, issued, decision = nil, nil, nil, nil
	}
	settleCtx, cancelSettle := context.WithTimeout(context.WithoutCancel(ctx), agentPersistenceTimeout)
	defer cancelSettle()
	if err := store.SettleMainConversationModelCall(settleCtx, call, ciphertext, responseDigest, response.Usage, issued, decision, unknown); err != nil {
		return ModelResponse{}, fmt.Errorf("settle main Agent model call: %w", err)
	}
	if callErr != nil {
		return ModelResponse{}, conversationRouteProviderError(callErr)
	}
	if unknown {
		return ModelResponse{}, domain.NewError(domain.CodeInvalidState, "main Agent model result or usage is unconfirmed")
	}
	if err := store.ValidateMainConversationModelDelivery(ctx, call); err != nil {
		return ModelResponse{}, err
	}
	return response, nil
}

func (s *ModelGatewayService) RecoverMainConversationModelOutput(ctx context.Context, claim ConversationRouteClaim,
	value ConversationRouteContext, identity ConversationMainAgentIdentity) (ModelResponse, error) {
	store, ok := s.store.(MainConversationModelStore)
	if !ok || s.responseSealer == nil || ValidateConversationMainAgentIdentity(claim, identity) != nil ||
		!conversationRouteContextMatchesClaim(value, claim) {
		return ModelResponse{}, domain.NewError(domain.CodeUnsupported, "main Agent model recovery is unavailable")
	}
	record, err := store.RecoverMainConversationModelCall(ctx, claim, value, identity)
	if err != nil {
		return ModelResponse{}, err
	}
	response, err := openMainConversationModelResponse(s.responseSealer, identity, claim.Message.ID, record)
	if err != nil || len(response.ToolCalls) != 0 || response.StopReason != "stop" || strings.TrimSpace(response.Text) == "" {
		return ModelResponse{}, domain.NewError(domain.CodeInvalidState, "main Agent final model result is unavailable")
	}
	return response, nil
}
