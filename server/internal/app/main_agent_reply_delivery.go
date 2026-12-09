package app

import (
	"context"
	"errors"
)

var ErrMainAgentReplyDeliveryInterrupted = errors.New("main Agent reply delivery was interrupted")
var ErrMainAgentReplySnapshotChanged = errors.New("main Agent reply routing snapshot changed")
var ErrMainAgentReplyPrivacyChanged = errors.New("main Agent reply privacy context changed")
var ErrMainAgentReplyAuthorizationChanged = errors.New("main Agent reply authorization changed")
var ErrMainAgentReplyIntegrityInvalid = errors.New("main Agent reply evidence is invalid")

type MainAgentReplyBlockReason string

const (
	MainAgentReplyAuthorizationChanged  MainAgentReplyBlockReason = "authorization_changed"
	MainAgentReplyPrivacyChanged        MainAgentReplyBlockReason = "privacy_context_changed"
	MainAgentReplyIntegrityInvalid      MainAgentReplyBlockReason = "integrity_invalid"
	MainAgentReplySensitiveEgressDenied MainAgentReplyBlockReason = "sensitive_egress_denied"
)

func (r MainAgentReplyBlockReason) Valid() bool {
	switch r {
	case MainAgentReplyAuthorizationChanged, MainAgentReplyPrivacyChanged, MainAgentReplyIntegrityInvalid, MainAgentReplySensitiveEgressDenied:
		return true
	default:
		return false
	}
}

func MainAgentReplyBlockReasonForError(err error) (MainAgentReplyBlockReason, bool) {
	if errors.Is(err, ErrMainAgentReplyPrivacyChanged) {
		return MainAgentReplyPrivacyChanged, true
	}
	if errors.Is(err, ErrMainAgentReplyAuthorizationChanged) {
		return MainAgentReplyAuthorizationChanged, true
	}
	if errors.Is(err, ErrMainAgentReplyIntegrityInvalid) {
		return MainAgentReplyIntegrityInvalid, true
	}
	return "", false
}

// MainAgentReplyDelivery is an internal continuation of an already verified
// reply. A partial delivery remains attached to the original pending message.
type MainAgentReplyDelivery interface {
	BeginMainAgentReplyDelivery(context.Context, ConversationRouteClaim, ConversationRouteSnapshot, string) error
	DeliverNextMainAgentReply(context.Context, ConversationRouteClaim) (found bool, completed bool, err error)
	BlockMainAgentReplyDelivery(context.Context, ConversationRouteClaim, string, MainAgentReplyBlockReason) (blocked bool, err error)
}

// ConversationPrivacyBlocker records the status of a newly claimed turn in a
// session whose prior private output was interrupted. It performs no model or
// tool work and does not read the blocked stage contents.
type ConversationPrivacyBlocker interface {
	FailPrivacyBlockedConversationTurn(context.Context, ConversationRouteClaim) (bool, error)
}
