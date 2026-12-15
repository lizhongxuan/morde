package worker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"math/big"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain"
)

const cloudDSHMainAgentCompactionLease = 30 * time.Minute

func cloudDSHMainAgentCompactionOperation(claim app.ConversationRouteClaim,
	identity app.ConversationMainAgentIdentity, modelID string, through int64, raw json.RawMessage) (string, []byte, error) {
	if !domain.ValidMessageID(claim.Message.ID) || !domain.ValidModelConnectionID(modelID) || through < 0 ||
		through > 1<<53-1 || len(raw) == 0 || len(raw) > maxCloudDSHCompactionModelRequestBytes ||
		!uniqueCloudDSHJSON(raw) || app.ValidateConversationMainAgentIdentity(claim, identity) != nil {
		return "", nil, domain.InvalidArgument("main_agent_compaction", "DSH compaction request is invalid")
	}
	requestDigest := sha256.Sum256(raw)
	material, err := json.Marshal(struct {
		ServiceInstanceID string
		OwnerID           string
		ActorID           string
		ConversationID    string
		MessageID         string
		Authorization     int64
		ProjectID         string
		SessionID         string
		ModelID           string
		Through           int64
		RequestSHA256     []byte
	}{claim.ServiceInstanceID, claim.Message.OwnerID, claim.Message.ActorID, claim.Message.ConversationID,
		claim.Message.ID, claim.Authorization.Version, claim.Input.ProjectID, identity.SessionID, modelID, through, requestDigest[:]})
	if err != nil {
		return "", nil, errors.New("DSH compaction identity could not be encoded")
	}
	digest := sha256.Sum256(material)
	// Operation IDs are limited to eight characters by the shared summary
	// store. Encode the full digest into the available base36 suffix instead
	// of truncating it to seven hexadecimal characters.
	const alphabet = "0123456789abcdefghijklmnopqrstuvwxyz"
	value := new(big.Int).SetBytes(digest[:])
	base := big.NewInt(int64(len(alphabet)))
	suffix := make([]byte, 7)
	for index := len(suffix) - 1; index >= 0; index-- {
		remainder := new(big.Int)
		value.QuoRem(value, base, remainder)
		suffix[index] = alphabet[remainder.Int64()]
	}
	return "o" + string(suffix), append([]byte(nil), digest[:]...), nil
}

func (c *CloudDSHConversationCoordinator) completeMainAgentCompactionModel(ctx context.Context,
	claim app.ConversationRouteClaim, identity app.ConversationMainAgentIdentity, modelID string,
	through int64, raw json.RawMessage) (app.ModelResponse, error) {
	models, ok := c.options.Models.(CloudDSHConversationSummaryModelGateway)
	if !ok || c.options.SummaryStore == nil || c.options.MainAgentCheckpoints == nil || ctx == nil {
		return app.ModelResponse{}, domain.NewError(domain.CodeUnsupported, "main Agent compaction model gateway is unavailable")
	}
	resolvedModel, contextWindow, err := models.ResolveConversationSummaryModel(ctx, claim)
	if err != nil {
		return app.ModelResponse{}, err
	}
	if resolvedModel != modelID || !domain.ValidModelConnectionID(modelID) || contextWindow < 4096 ||
		contextWindow > app.MaxModelContextWindowTokens {
		return app.ModelResponse{}, domain.NewError(domain.CodeConflict, "main Agent compaction model selection changed")
	}
	scope, err := app.ConversationMainAgentCompactionScopeForClaim(claim, identity.SessionID)
	if err != nil {
		return app.ModelResponse{}, err
	}
	operationID, inputDigest, err := cloudDSHMainAgentCompactionOperation(claim, identity, modelID, through, raw)
	if err != nil {
		return app.ModelResponse{}, err
	}
	head, err := c.options.SummaryStore.ReadConversationSummaryHeadForIdentity(ctx, claim, scope)
	if err != nil {
		return app.ModelResponse{}, err
	}
	if head.Identity != scope || head.Version != 0 {
		return app.ModelResponse{}, domain.NewError(domain.CodeConflict, "main Agent compaction scope changed")
	}
	leaseOwner := "main_agent_compaction_" + operationID
	operation, _, err := c.options.SummaryStore.ClaimConversationSummaryOperation(ctx, app.ClaimConversationSummaryOperation{
		Claim: claim, Identity: scope, OperationID: operationID, InputSHA256: inputDigest,
		BaselineVersion: head.Version, LeaseOwner: leaseOwner, LeaseDuration: cloudDSHMainAgentCompactionLease,
	})
	if err != nil {
		return app.ModelResponse{}, err
	}
	if operation.Identity != scope || operation.OperationID != operationID ||
		(operation.State != "claimed" && operation.State != "checkpointed") || operation.LeaseOwner != leaseOwner ||
		operation.LeaseVersion < 1 || !bytes.Equal(operation.InputSHA256, inputDigest) || operation.BaselineVersion != head.Version {
		return app.ModelResponse{}, domain.NewError(domain.CodeConflict, "main Agent compaction operation lease is unavailable")
	}
	completed := false
	defer func() {
		if completed {
			return
		}
		releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = c.options.SummaryStore.ReleaseConversationSummaryOperation(releaseCtx, app.ConversationSummaryOperationRelease{
			Claim: claim, Identity: scope, OperationID: operation.OperationID, LeaseOwner: leaseOwner,
			LeaseVersion: operation.LeaseVersion, State: "failed",
		})
	}()
	checkpointHead, err := c.options.MainAgentCheckpoints.Head(ctx, claim, identity)
	if err != nil {
		return app.ModelResponse{}, err
	}
	if checkpointHead.Through != through || len(checkpointHead.Digest) != sha256.Size {
		return app.ModelResponse{}, domain.NewError(domain.CodeConflict, "main Agent compaction checkpoint changed")
	}
	if _, err := c.options.SummaryStore.SaveConversationSummaryCheckpoint(ctx, app.ConversationSummaryCheckpoint{
		Claim: claim, Identity: scope, OperationID: operationID, LeaseOwner: leaseOwner,
		LeaseVersion: operation.LeaseVersion, SessionID: identity.SessionID, Through: through,
		SHA256: checkpointHead.Digest,
	}); err != nil {
		return app.ModelResponse{}, err
	}
	fence := app.ConversationSummaryModelFence{Claim: claim, Identity: scope, OperationID: operationID,
		InputSHA256: inputDigest, LeaseOwner: leaseOwner, LeaseVersion: operation.LeaseVersion,
		SessionID: identity.SessionID, ThroughSequence: through, BaselineVersion: head.Version,
		ContextWindowTokens: contextWindow}
	response, err := models.CompleteConversationSummaryDSHModel(ctx, fence, modelID, raw)
	if err != nil {
		return app.ModelResponse{}, err
	}
	if !validCloudDSHCompactionModelResponse(response) {
		return app.ModelResponse{}, domain.NewError(domain.CodeInvalidState, "main Agent compaction response is invalid")
	}
	completed = true
	return response, nil
}
