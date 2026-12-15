package app

import "context"

// MainAgentTurnPrivacyFence fixes the authorization and versions of personal
// preferences before a progress-v1 turn can enter the DSH runtime.
type MainAgentTurnPrivacyFence interface {
	BeginMainAgentTurnPrivacyFence(context.Context, ConversationRouteClaim, *ConversationRoutePersonalPreferenceSnapshot) error
	CheckExistingMainAgentTurnPrivacyFence(context.Context, ConversationRouteClaim) (bool, error)
}
