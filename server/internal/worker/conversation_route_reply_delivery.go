package worker

import (
	"context"
	"errors"
	"time"

	"morde/server/internal/app"
)

func (w *ConversationRouteWorker) failPrivacyBlockedConversationTurn(ctx context.Context,
	claim app.ConversationRouteClaim) (bool, error) {
	blocker, ok := w.options.Actions.(app.ConversationPrivacyBlocker)
	if !ok {
		return false, nil
	}
	blocked, err := blocker.FailPrivacyBlockedConversationTurn(ctx, claim)
	if blocked && err == nil && w.options.Changes != nil {
		w.options.Changes.Notify(claim.Message.OwnerID, claim.Message.ConversationID)
	}
	return blocked, err
}

func (w *ConversationRouteWorker) blockMainAgentTurnOnError(ctx context.Context,
	claim app.ConversationRouteClaim, stageID string, cause error) (bool, error) {
	reason, ok := app.MainAgentReplyBlockReasonForError(cause)
	if !ok || ctx.Err() != nil {
		return false, nil
	}
	delivery, ok := w.options.Actions.(app.MainAgentReplyDelivery)
	if !ok {
		return false, nil
	}
	blocked, err := delivery.BlockMainAgentReplyDelivery(ctx, claim, stageID, reason)
	if blocked && err == nil && w.options.Changes != nil {
		w.options.Changes.Notify(claim.Message.OwnerID, claim.Message.ConversationID)
	}
	return blocked, err
}

// An admitted stage is checked before loading a new model context. The Store
// owns publication, durable batch cursors and the lease/authorization fence.
func (w *ConversationRouteWorker) resumeMainAgentReplyDelivery(ctx context.Context,
	claim app.ConversationRouteClaim) (bool, error) {
	if claim.ProgressContractVersion != 1 || !claim.MainAgentToolsEnabled || claim.Input.ResultReviewID != "" ||
		claim.Input.ResponseMode == app.ConversationResponseLongForm {
		return false, nil
	}
	delivery, ok := w.options.Actions.(app.MainAgentReplyDelivery)
	if !ok {
		return false, nil
	}
	found, complete, err := delivery.DeliverNextMainAgentReply(ctx, claim)
	if err != nil {
		if errors.Is(err, app.ErrMainAgentReplyDeliveryInterrupted) {
			if w.options.Changes != nil {
				w.options.Changes.Notify(claim.Message.OwnerID, claim.Message.ConversationID)
			}
			return true, nil
		}
		if reason, shouldBlock := app.MainAgentReplyBlockReasonForError(err); shouldBlock {
			blocked, blockErr := delivery.BlockMainAgentReplyDelivery(ctx, claim, "", reason)
			if blockErr != nil {
				return found, errors.Join(err, blockErr)
			}
			if blocked {
				if w.options.Changes != nil {
					w.options.Changes.Notify(claim.Message.OwnerID, claim.Message.ConversationID)
				}
				return true, nil
			}
		}
		return found, err
	}
	if !found {
		return found, err
	}
	if w.options.Changes != nil {
		w.options.Changes.Notify(claim.Message.OwnerID, claim.Message.ConversationID)
	}
	if !complete {
		return true, w.options.Actions.DeferConversationRoute(ctx, claim, time.Second)
	}
	return true, nil
}
