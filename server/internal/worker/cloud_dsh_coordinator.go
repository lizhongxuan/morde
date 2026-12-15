package worker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"morde/server/internal/app"
	"morde/server/internal/domain"
)

type CloudDSHCoordinatorModelGateway interface {
	ResolveConversationRouteModel(context.Context, app.ConversationRouteClaim) (string, error)
	RecoverConversationCoordinatorModelOutput(context.Context, app.ConversationRouteClaim, app.ConversationRouteContext) (app.ModelResponse, error)
	CompleteConversationCoordinatorModel(context.Context, app.ConversationRouteClaim, app.ConversationRouteContext,
		string, int64, json.RawMessage) (app.ModelResponse, error)
}

type cloudDSHCoordinatorRouteFallback interface {
	ClassifyConversationRoute(context.Context, app.ConversationRouteClaim, app.ConversationRouteContext) (app.ConversationRouteDecision, error)
}

type CloudDSHCoordinatorCheckpoints interface {
	Head(context.Context, app.ConversationRouteClaim, app.ConversationCoordinatorIdentity, []byte) (app.ConversationCoordinatorCheckpointHead, error)
	Save(context.Context, app.ConversationCoordinatorCheckpointCommand) (bool, error)
	ReadPage(context.Context, app.ConversationCoordinatorCheckpointPageRequest) (app.ConversationCoordinatorCheckpointPage, error)
}

type cloudDSHCoordinatorStream interface {
	read(context.Context) (cloudDSHCoordinatorFrame, error)
	runtimeSequence() int64
}

type cloudDSHCoordinatorTurn struct {
	stream        cloudDSHCoordinatorStream
	through       int64
	checkpointIDs map[string]struct{}
	readThrough   int64
	pageReadIDs   map[string]struct{}
}

func (t *cloudDSHCoordinatorTurn) read(ctx context.Context) (cloudDSHCoordinatorFrame, error) {
	return t.stream.read(ctx)
}

type cloudDSHCoordinatorRuntime interface {
	StartCoordinator(context.Context, app.ConversationRouteClaim, app.ConversationCoordinatorIdentity, map[string]any) (cloudDSHCoordinatorStream, error)
	WriteCoordinatorFrame(context.Context, app.ConversationCoordinatorIdentity, int64, map[string]any) error
	StopCoordinator(context.Context, app.ConversationCoordinatorIdentity, int64) error
}

type cloudDSHCoordinatorRuntimeManager interface {
	Acquire(context.Context, string, string) (cloudDSHCoordinatorRuntime, error)
}

type cloudDSHCoordinatorAccountRuntimeManager struct {
	manager *CloudDSHAccountRuntimeManager
}

type cloudDSHCoordinatorAccountRuntime struct {
	manager     *CloudDSHAccountRuntimeManager
	session     *cloudDSHAccountRuntimeSession
	coordinator *cloudDSHAccountCoordinator
}

type cloudDSHCoordinatorAccountStream struct {
	coordinator *cloudDSHAccountCoordinator
}

func (m cloudDSHCoordinatorAccountRuntimeManager) Acquire(ctx context.Context, ownerID, conversationID string) (cloudDSHCoordinatorRuntime, error) {
	session, err := m.manager.Acquire(ctx, ownerID, conversationID)
	if err != nil {
		return nil, err
	}
	return &cloudDSHCoordinatorAccountRuntime{manager: m.manager, session: session}, nil
}

func (r *cloudDSHCoordinatorAccountRuntime) StartCoordinator(ctx context.Context, claim app.ConversationRouteClaim,
	identity app.ConversationCoordinatorIdentity, start map[string]any) (cloudDSHCoordinatorStream, error) {
	coordinator, err := r.session.StartCoordinator(ctx, claim, identity, start)
	if err != nil {
		return nil, err
	}
	r.coordinator = coordinator
	return cloudDSHCoordinatorAccountStream{coordinator: coordinator}, nil
}

func (r *cloudDSHCoordinatorAccountRuntime) WriteCoordinatorFrame(ctx context.Context,
	identity app.ConversationCoordinatorIdentity, sequence int64, frame map[string]any) error {
	return r.session.writeCoordinatorFrameForAttempt(ctx, r.coordinator, identity, sequence, frame)
}

func (r *cloudDSHCoordinatorAccountRuntime) StopCoordinator(ctx context.Context,
	identity app.ConversationCoordinatorIdentity, sequence int64) error {
	return r.manager.StopCoordinator(ctx, r.session, r.coordinator, identity, sequence)
}

func (s cloudDSHCoordinatorAccountStream) read(ctx context.Context) (cloudDSHCoordinatorFrame, error) {
	return s.coordinator.read(ctx)
}

func (s cloudDSHCoordinatorAccountStream) runtimeSequence() int64 { return s.coordinator.sequence }

type CloudDSHConversationCoordinatorOptions struct {
	AccountRuntimes       *CloudDSHAccountRuntimeManager
	Models                CloudDSHCoordinatorModelGateway
	Checkpoints           CloudDSHCoordinatorCheckpoints
	MainAgentCheckpoints  *app.ConversationMainAgentCheckpointService
	MainAgentReplyStages  *app.MainAgentReplyStageService
	MainConversationTools *app.MainConversationToolBroker
	ConversationTurnGates *app.ConversationTurnGateService
	SummaryStore          app.ConversationSummaryStore
}

// CloudDSHConversationCoordinator runs one isolated DSH turn for one persisted
// message route without fabricating a Task identity.
type CloudDSHConversationCoordinator struct {
	options      CloudDSHConversationCoordinatorOptions
	runtimes     cloudDSHCoordinatorRuntimeManager
	mainRuntimes cloudDSHMainConversationRuntimeManager
}

func NewCloudDSHConversationCoordinator(options CloudDSHConversationCoordinatorOptions) (*CloudDSHConversationCoordinator, error) {
	if options.AccountRuntimes == nil || options.Models == nil || options.Checkpoints == nil {
		return nil, errors.New("DSH conversation coordinator requires runtime, model gateway and checkpoint services")
	}
	return &CloudDSHConversationCoordinator{options: options,
		runtimes:     cloudDSHCoordinatorAccountRuntimeManager{manager: options.AccountRuntimes},
		mainRuntimes: cloudDSHMainConversationAccountRuntimeManager{manager: options.AccountRuntimes}}, nil
}

func (c *CloudDSHConversationCoordinator) ResolveConversationRouteModel(ctx context.Context, claim app.ConversationRouteClaim) (string, error) {
	return c.options.Models.ResolveConversationRouteModel(ctx, claim)
}

// ResolveConversationRouteContextWindow reports the selected model's configured
// capacity through the model gateway. The route worker sizes classification input
// against this window; without the delegation the worker silently falls back to
// the 4096-token minimum and long conversations fail before classification.
func (c *CloudDSHConversationCoordinator) ResolveConversationRouteContextWindow(ctx context.Context,
	claim app.ConversationRouteClaim, modelID string) (int, bool, error) {
	resolver, ok := c.options.Models.(interface {
		ResolveConversationRouteContextWindow(context.Context, app.ConversationRouteClaim, string) (int, bool, error)
	})
	if !ok {
		return 4096, false, nil
	}
	return resolver.ResolveConversationRouteContextWindow(ctx, claim, modelID)
}

// coordinatorRouteContentMatchesClaim checks that the classify context belongs
// to this claim. The route carries a bounded preview by design for messages
// over 2048 bytes, so a truncated context can never equal the full message
// text; instead the preview must name this claim's message, either as the
// current message or as the first source of an aggregated input. The model
// request builder validates the preview's digest and length binding right
// after this check, so this function only establishes identity, not shape.
func coordinatorRouteContentMatchesClaim(value app.ConversationRouteContext, claim app.ConversationRouteClaim) bool {
	if !value.ContentTruncated {
		if value.Content == claim.Message.Content {
			return true
		}
		// Aggregated input: the merged text differs from the root message
		// by design. The first source is the root and must name this claim.
		return len(value.ContentSources) > 0 && value.ContentSources[0].MessageID == claim.Message.ID
	}
	if value.CurrentMessageID == claim.Message.ID {
		return true
	}
	return len(value.ContentSources) > 0 && value.ContentSources[0].MessageID == claim.Message.ID
}

// coordinatorRouteOutputTokens raises the route classification output
// budget above the minimum-window-safe default when the selected model
// window leaves room for it. The builder always emits the 512-token
// default so a route request still fits the 4096-token minimum window;
// with a large window (DeepSeek Flash reports 1,048,576 tokens) a reply
// that quotes or summarizes previous conversation may legitimately need
// more, and the 512-token default truncated such answers mid-JSON on
// every attempt. The raise reuses the gateway's exact fit check, so it
// can never pick a budget the request does not fit; unknown capacity or
// a resolution failure keeps the default.
func coordinatorRouteOutputTokens(ctx context.Context, coordinator *CloudDSHConversationCoordinator,
	claim app.ConversationRouteClaim, modelID string, request app.ModelRequest) int {
	if coordinator == nil || ctx == nil {
		return request.MaxOutputTokens
	}
	window, known, err := coordinator.ResolveConversationRouteContextWindow(ctx, claim, modelID)
	if err != nil || !known {
		return request.MaxOutputTokens
	}
	for _, candidate := range []int{app.MaxConversationRouteModelOutputTokens, 1024} {
		if candidate <= request.MaxOutputTokens {
			continue
		}
		trial := request
		trial.MaxOutputTokens = candidate
		if app.ConversationRouteInputFitsContextWindow(trial, window) {
			return candidate
		}
	}
	return request.MaxOutputTokens
}

func (c *CloudDSHConversationCoordinator) ClassifyConversationRoute(ctx context.Context, claim app.ConversationRouteClaim,
	value app.ConversationRouteContext) (app.ConversationRouteDecision, error) {
	if claim.ExecutionVersion == app.ConversationRouteExecutionVersionMainAgent {
		return c.ClassifyMainConversation(ctx, claim, value)
	}
	if ctx == nil || value.ModelID == "" || claim.Message.ID == "" || value.ActorID != claim.Message.ActorID ||
		!coordinatorRouteContentMatchesClaim(value, claim) {
		return app.ConversationRouteDecision{}, domain.InvalidArgument("coordinator", "coordinator route context is invalid")
	}
	identity := cloudDSHCoordinatorIdentity(claim, value)
	if err := app.ValidateConversationCoordinatorIdentity(claim, identity); err != nil {
		return app.ConversationRouteDecision{}, err
	}
	value, contextDigest, head, err := c.conversationRouteCheckpoint(ctx, claim, identity, value)
	if err != nil {
		return app.ConversationRouteDecision{}, err
	}
	conversationRouteStage(ctx, "coordinator_checkpoint_checked")
	request, err := app.ConversationRouteModelRequest(value)
	if err != nil {
		return app.ConversationRouteDecision{}, err
	}
	if len(request.Input) != 1 || request.Input[0].Text == "" || len(request.Input[0].Images) != 0 || len(request.Tools) != 0 {
		return app.ConversationRouteDecision{}, domain.InvalidArgument("coordinator", "coordinator context must be text-only")
	}
	outputTokens := request.MaxOutputTokens
	if value.ResultReview != nil {
		if resolver, ok := c.options.Models.(interface {
			ResolveConversationResultReviewOutputTokens(context.Context, app.ConversationRouteClaim, string, app.ModelRequest) (int, error)
		}); ok {
			outputTokens, err = resolver.ResolveConversationResultReviewOutputTokens(ctx, claim, value.ModelID, request)
			if err != nil {
				return app.ConversationRouteDecision{}, err
			}
		}
	} else {
		outputTokens = coordinatorRouteOutputTokens(ctx, c, claim, value.ModelID, request)
	}
	start := map[string]any{
		"type": "coordinator_start", "version": 1, "context_role": "coordinator",
		"conversation_id": identity.ConversationID, "message_id": identity.MessageID,
		"owner_id": identity.OwnerID, "actor_id": identity.ActorID, "agent_id": identity.AgentID, "generation": identity.Generation,
		"authorization_version": identity.AuthorizationVersion, "session_id": identity.SessionID,
		"purpose": identity.Purpose, "operation_id": identity.OperationID,
		"model": value.ModelID, "tools": []any{},
		"system_prompt": request.Instructions, "max_tokens": outputTokens,
		"resume": head.Through >= 0,
	}
	if head.Through >= 0 {
		start["checkpoint_through_seq"] = head.Through
		start["checkpoint_sha256"] = hex.EncodeToString(head.Digest)
	} else {
		start["prompt"] = request.Input[0].Text
	}
	runtime, err := c.runtimes.Acquire(ctx, claim.Message.OwnerID, claim.Message.ConversationID)
	if err != nil {
		var startup interface{ RuntimeStartupStage() string }
		if isOwnerExecutionDisabled(err) || errors.As(err, &startup) {
			if fallback, ok := c.options.Models.(cloudDSHCoordinatorRouteFallback); ok {
				// The fallback has no tools; task actions remain blocked below.
				decision, fallbackErr := fallback.ClassifyConversationRoute(ctx, claim, value)
				if fallbackErr != nil {
					if stage := cloudDSHSafeRuntimeStartupStage(err); stage != "" {
						return app.ConversationRouteDecision{}, cloudDSHStartupFailure(stage, fallbackErr.Error(), fallbackErr)
					}
					return app.ConversationRouteDecision{}, fallbackErr
				}
				if decision.Action != app.ConversationRouteReply && decision.Action != app.ConversationRouteClarify {
					if startup != nil && !isOwnerExecutionDisabled(err) {
						return app.ConversationRouteDecision{}, err
					}
					return app.ConversationRouteDecision{Action: app.ConversationRouteClarify,
						Question:    "当前账号的云端执行权限尚未启用，暂时不能启动任务或使用工具。请联系管理员启用后重试。",
						ModelOutput: decision.ModelOutput}, nil
				}
				return decision, nil
			}
		}
		return app.ConversationRouteDecision{}, err
	}
	conversationRouteStage(ctx, "coordinator_runtime_acquired")
	stream, err := runtime.StartCoordinator(ctx, claim, identity, start)
	if err != nil {
		return app.ConversationRouteDecision{}, err
	}
	conversationRouteStage(ctx, "coordinator_started")
	sequence := stream.runtimeSequence()
	if sequence < 1 {
		return app.ConversationRouteDecision{}, errors.New("DSH coordinator runtime sequence is invalid")
	}
	session := &cloudDSHCoordinatorTurn{stream: stream, through: head.Through,
		checkpointIDs: make(map[string]struct{}),
		readThrough:   -1, pageReadIDs: make(map[string]struct{})}
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		_ = runtime.StopCoordinator(stopCtx, identity, sequence)
	}()

	var lastModel *app.ModelResponse
	for {
		frame, readErr := session.read(ctx)
		if readErr != nil {
			return app.ConversationRouteDecision{}, readErr
		}
		switch frame.Type {
		case "checkpoint":
			if frame.ID == "" || frame.From == nil || frame.Through == nil || *frame.From != session.through+1 ||
				*frame.Through < *frame.From || *frame.Through > 1<<53-1 || len(frame.Payload) == 0 ||
				len(frame.Payload) > 1<<20 || !utf8.ValidString(frame.Payload) || !uniqueCloudDSHJSON([]byte(frame.Payload)) ||
				!cloudDSHDigest([]byte(frame.Payload), frame.SHA256) {
				return app.ConversationRouteDecision{}, errors.New("DSH coordinator checkpoint is invalid")
			}
			if _, exists := session.checkpointIDs[frame.ID]; exists || len(session.checkpointIDs) >= 4096 {
				return app.ConversationRouteDecision{}, errors.New("DSH coordinator checkpoint identity is repeated")
			}
			digest, _ := hex.DecodeString(frame.SHA256)
			_, err := c.options.Checkpoints.Save(ctx, app.ConversationCoordinatorCheckpointCommand{Claim: claim, Identity: identity,
				ContextDigest: contextDigest, From: *frame.From, Through: *frame.Through, Digest: digest, Payload: []byte(frame.Payload)})
			if err != nil {
				return app.ConversationRouteDecision{}, err
			}
			session.checkpointIDs[frame.ID] = struct{}{}
			session.through = *frame.Through
			if err := runtime.WriteCoordinatorFrame(ctx, identity, sequence, map[string]any{"type": "checkpoint_ack", "context_role": "coordinator",
				"conversation_id": identity.ConversationID, "message_id": identity.MessageID, "owner_id": identity.OwnerID, "actor_id": identity.ActorID,
				"agent_id": identity.AgentID, "generation": identity.Generation, "authorization_version": identity.AuthorizationVersion,
				"session_id": identity.SessionID, "purpose": identity.Purpose, "operation_id": identity.OperationID,
				"id": frame.ID, "ok": true, "through_seq": session.through, "sha256": frame.SHA256}); err != nil {
				return app.ConversationRouteDecision{}, err
			}
		case "checkpoint_read":
			if frame.ID == "" || frame.From == nil || *frame.From < 0 || *frame.From > head.Through ||
				*frame.From != session.readThrough+1 || len(session.pageReadIDs) >= 100_000 {
				return app.ConversationRouteDecision{}, errors.New("DSH coordinator checkpoint read is invalid")
			}
			if _, exists := session.pageReadIDs[frame.ID]; exists {
				return app.ConversationRouteDecision{}, errors.New("DSH coordinator checkpoint read identity is repeated")
			}
			page, err := c.options.Checkpoints.ReadPage(ctx, app.ConversationCoordinatorCheckpointPageRequest{Claim: claim,
				Identity: identity, ContextDigest: contextDigest, From: *frame.From, Through: head.Through, ThroughDigest: head.Digest})
			if err != nil || page.From != *frame.From || page.Through < page.From || page.Through > head.Through ||
				len(page.Payload) == 0 || !cloudDSHDigest(page.Payload, hex.EncodeToString(page.Digest)) {
				return app.ConversationRouteDecision{}, errors.New("DSH coordinator checkpoint page is unavailable")
			}
			if page.Through == head.Through && !cloudDSHDigest(page.Payload, hex.EncodeToString(head.Digest)) {
				return app.ConversationRouteDecision{}, errors.New("DSH coordinator checkpoint digest is invalid")
			}
			if err := runtime.WriteCoordinatorFrame(ctx, identity, sequence, map[string]any{"type": "checkpoint_page", "context_role": "coordinator",
				"conversation_id": identity.ConversationID, "message_id": identity.MessageID, "owner_id": identity.OwnerID, "actor_id": identity.ActorID,
				"agent_id": identity.AgentID, "generation": identity.Generation, "authorization_version": identity.AuthorizationVersion,
				"session_id": identity.SessionID, "purpose": identity.Purpose, "operation_id": identity.OperationID,
				"id": frame.ID, "ok": true, "from_seq": page.From, "through_seq": page.Through,
				"payload": string(page.Payload), "sha256": hex.EncodeToString(page.Digest)}); err != nil {
				return app.ConversationRouteDecision{}, err
			}
			session.pageReadIDs[frame.ID] = struct{}{}
			session.readThrough = page.Through
		case "model":
			if frame.ID == "" || frame.Through == nil || *frame.Through != session.through || session.through < 0 ||
				!cloudDSHDigest(frame.Request, frame.SHA256) || len(frame.Request) == 0 || lastModel != nil {
				return app.ConversationRouteDecision{}, errors.New("DSH coordinator model request is invalid")
			}
			callID, err := app.DSHConversationCoordinatorModelCallID(identity.ConversationID, identity.MessageID, identity.SessionID, session.through)
			if err != nil || frame.ID != callID {
				return app.ConversationRouteDecision{}, errors.New("DSH coordinator model identity is invalid")
			}
			conversationRouteStage(ctx, "coordinator_model_started")
			response, err := c.options.Models.CompleteConversationCoordinatorModel(ctx, claim, value, identity.SessionID, session.through, frame.Request)
			if err != nil || !validCoordinatorModelResponse(response, app.MaxConversationRouteModelOutputBytes) {
				if err == nil {
					err = errors.New("DSH coordinator model response is invalid")
				}
				return app.ConversationRouteDecision{}, err
			}
			conversationRouteStage(ctx, "coordinator_model_completed")
			lastModel = &response
			if err := writeCloudDSHCoordinatorModel(ctx, runtime, identity, sequence, frame.ID, response,
				app.MaxConversationRouteModelOutputBytes); err != nil {
				return app.ConversationRouteDecision{}, err
			}
		case "model_cancel":
			if lastModel == nil || frame.ID == "" {
				return app.ConversationRouteDecision{}, errors.New("DSH coordinator model cancellation identity is invalid")
			}
		case "coordinator_settled":
			if frame.State != "completed" || frame.Through == nil || *frame.Through != session.through ||
				!app.ValidConversationRouteModelOutput(frame.Result) || strings.TrimSpace(frame.Result) == "" {
				return app.ConversationRouteDecision{}, errors.New("DSH coordinator did not settle a verified model result")
			}
			if lastModel == nil {
				response, err := c.options.Models.RecoverConversationCoordinatorModelOutput(ctx, claim, value)
				if err != nil {
					return app.ConversationRouteDecision{}, err
				}
				lastModel = &response
			}
			if frame.Result != lastModel.Text {
				return app.ConversationRouteDecision{}, errors.New("DSH coordinator result does not match its metered model output")
			}
			decision := app.ParseConversationRouteDecisionForContext(frame.Result, value)
			if lastModel.StopReason != "stop" || len(lastModel.ToolCalls) != 0 {
				decision = app.ParseConversationRouteDecisionForContext("", value)
				decision.InvalidOutputLengthBytes = len(frame.Result)
				decision.InvalidOutputUTF8Valid = utf8.ValidString(frame.Result)
				decision.InvalidOutputCategory = "model_completion_shape"
				if lastModel.StopReason == "content_filter" {
					decision.InvalidOutputCategory = "model_content_filtered"
				}
			}
			if !decision.InvalidOutput {
				decision.ModelOutput = frame.Result
			}
			return decision, nil
		case "coordinator_failed", "coordinator_terminated", "failed":
			return app.ConversationRouteDecision{}, errors.New("DSH coordinator turn did not complete")
		default:
			return app.ConversationRouteDecision{}, fmt.Errorf("unsupported DSH coordinator frame %q", frame.Type)
		}
	}
}

// Existing coordinator checkpoints must resume with precisely the prompt they
// were created with. New checkpoints may use compact historical previews;
// neither projection permits a checkpoint from a changed route context.
func (c *CloudDSHConversationCoordinator) conversationRouteCheckpoint(ctx context.Context, claim app.ConversationRouteClaim,
	identity app.ConversationCoordinatorIdentity, value app.ConversationRouteContext) (app.ConversationRouteContext, []byte,
	app.ConversationCoordinatorCheckpointHead, error) {
	value.CompactPriorRequestPreviews = false
	legacyDigest, err := app.ConversationCoordinatorContextDigest(value)
	if err != nil {
		return value, nil, app.ConversationCoordinatorCheckpointHead{}, err
	}
	head, legacyErr := c.options.Checkpoints.Head(ctx, claim, identity, legacyDigest)
	if legacyErr == nil && head.Through >= 0 &&
		(len(head.ContextDigest) != sha256.Size || !bytes.Equal(head.ContextDigest, legacyDigest)) {
		legacyErr = domain.NewError(domain.CodeConflict, "coordinator context changed since its checkpoint")
	}
	if legacyErr == nil && head.Through >= 0 {
		return value, legacyDigest, head, nil
	}
	if legacyErr != nil && domain.CodeOf(legacyErr) != domain.CodeConflict {
		return value, nil, head, legacyErr
	}
	if !app.ConversationRouteHasCompactablePriorRequests(value) {
		if legacyErr != nil {
			return value, nil, head, legacyErr
		}
		return value, legacyDigest, head, nil
	}
	compact := value
	compact.CompactPriorRequestPreviews = true
	compactDigest, err := app.ConversationCoordinatorContextDigest(compact)
	if err != nil {
		return value, nil, head, err
	}
	if legacyErr == nil {
		return compact, compactDigest, head, nil
	}
	if bytes.Equal(legacyDigest, compactDigest) {
		return value, nil, head, legacyErr
	}
	compactHead, err := c.options.Checkpoints.Head(ctx, claim, identity, compactDigest)
	if err != nil {
		return value, nil, head, err
	}
	if compactHead.Through < 0 || len(compactHead.ContextDigest) != sha256.Size ||
		!bytes.Equal(compactHead.ContextDigest, compactDigest) {
		return value, nil, head, legacyErr
	}
	return compact, compactDigest, compactHead, nil
}

func (c *CloudDSHConversationCoordinator) ExplainConversationRouteFailure(ctx context.Context,
	claim app.ConversationRouteClaim, value app.ConversationRouteContext,
	diagnosis app.ConversationRouteFailureDiagnosis) (app.ConversationRouteDecision, error) {
	if !app.ValidConversationRouteFailureDiagnosis(diagnosis) {
		return app.ConversationRouteDecision{}, domain.InvalidArgument("route_failure_diagnosis", "route failure diagnosis is invalid")
	}
	value.FailureDiagnosis = &diagnosis
	return c.ClassifyConversationRoute(ctx, claim, value)
}

func isOwnerExecutionDisabled(err error) bool {
	var domainErr *domain.Error
	return errors.As(err, &domainErr) && domainErr.Code == domain.CodeConflict && domainErr.Details["state"] == "disabled"
}

func cloudDSHCoordinatorIdentity(claim app.ConversationRouteClaim, value app.ConversationRouteContext) app.ConversationCoordinatorIdentity {
	seed := strings.Join([]string{"morde-dsh-coordinator-session-v1", claim.ServiceInstanceID, claim.Message.OwnerID,
		claim.Message.ActorID, claim.Message.ConversationID, claim.Message.ID}, "\n")
	if value.ResultReview != nil {
		if value.ResultReview.RetryAttempt > 0 {
			// Retries must not resume a completed DSH turn from the previous attempt.
			seed += fmt.Sprintf("\nresult-review-retry:%d", value.ResultReview.RetryAttempt)
		}
	} else if claim.RouteAttempt > 0 {
		seed += fmt.Sprintf("\nroute-attempt:%d", claim.RouteAttempt)
	}
	if value.FailureDiagnosis != nil {
		seed += "\nroute-failure-explanation:" + value.FailureDiagnosis.Code + ":" + value.FailureDiagnosis.OutputCategory
	}
	digest := sha256.Sum256([]byte(seed))
	hexDigest := hex.EncodeToString(digest[:])
	return app.ConversationCoordinatorIdentity{ServiceInstanceID: claim.ServiceInstanceID, OwnerID: claim.Message.OwnerID,
		ActorID: claim.Message.ActorID, ConversationID: claim.Message.ConversationID, MessageID: claim.Message.ID,
		AgentID: "coord_" + hexDigest[:32], Generation: 1, AuthorizationVersion: claim.Authorization.Version,
		SessionID: "coord_session_" + hexDigest[:40], Purpose: "conversation"}
}

func validCoordinatorModelResponse(response app.ModelResponse, maxOutputBytes int) bool {
	return (response.StopReason == "stop" || response.StopReason == "length" || response.StopReason == "invalid_response" || response.StopReason == "content_filter") &&
		len(response.ToolCalls) == 0 && response.Usage.Known &&
		response.Usage.InputTokens >= 0 && response.Usage.OutputTokens >= 0 &&
		utf8.ValidString(response.Text) && len(response.Text) > 0 && len(response.Text) <= maxOutputBytes
}

func writeCloudDSHCoordinatorModel(ctx context.Context, runtime cloudDSHCoordinatorRuntime,
	identity app.ConversationCoordinatorIdentity, sequence int64, id string, response app.ModelResponse, maxOutputBytes int) error {
	if !validCoordinatorModelResponse(response, maxOutputBytes) || id == "" {
		return errors.New("DSH coordinator model response cannot be encoded")
	}
	base := map[string]any{"context_role": "coordinator", "conversation_id": identity.ConversationID,
		"message_id": identity.MessageID, "owner_id": identity.OwnerID, "actor_id": identity.ActorID, "agent_id": identity.AgentID,
		"generation": identity.Generation, "authorization_version": identity.AuthorizationVersion,
		"session_id": identity.SessionID, "purpose": identity.Purpose, "operation_id": identity.OperationID, "id": id}
	chunks := []any{
		map[string]any{"type": "block-start", "index": 0, "blockType": "text"},
		map[string]any{"type": "text-delta", "index": 0, "text": response.Text},
		map[string]any{"type": "block-end", "index": 0, "block": map[string]any{"type": "text", "text": response.Text}},
		map[string]any{"type": "usage", "usage": map[string]any{"inputTokens": response.Usage.InputTokens, "outputTokens": response.Usage.OutputTokens}},
		map[string]any{"type": "finish", "reason": map[string]any{"kind": "stop"}},
	}
	for index, chunk := range chunks {
		frame := map[string]any{"type": "model_chunk", "index": index, "chunk": chunk}
		for key, value := range base {
			frame[key] = value
		}
		if err := runtime.WriteCoordinatorFrame(ctx, identity, sequence, frame); err != nil {
			return err
		}
	}
	frame := map[string]any{"type": "model_end", "ok": true}
	for key, value := range base {
		frame[key] = value
	}
	return runtime.WriteCoordinatorFrame(ctx, identity, sequence, frame)
}
