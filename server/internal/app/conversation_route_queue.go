package app

import (
	"context"
	"time"

	"morde/server/internal/domain/conversation"
	"morde/server/internal/domain/task"
)

// ConversationRouteClaim identifies one leased, already accepted message.
type ConversationRouteClaim struct {
	Message               conversation.Message
	ServiceInstanceID     string
	Input                 ConversationRoutingInput
	Authorization         task.Authorization
	ExecutionVersion      int16
	MainAgentToolsEnabled bool
	// Fixed at receipt; an already accepted message never changes contracts.
	ProgressContractVersion      int16
	RouteAttempt                 int64
	AggregationStartedAt         time.Time
	AggregationDeadline          time.Time
	AggregationState             string
	LeaseOwner                   string
	LeaseVersion                 int64
	LeaseExpiresAt               time.Time
	MainAgentSessionLeaseVersion int64
	// MainAgentSessionGeneration is the conversation-scoped privacy epoch
	// captured atomically when this route claims the serialized main session.
	// Older/synthetic claims may leave it zero, which means the initial epoch.
	MainAgentSessionGeneration int64
}

const ConversationRouteExecutionVersionMainAgent int16 = 2

type ConversationRouteQueue interface {
	ClaimConversationRoute(context.Context, string, time.Duration) (ConversationRouteClaim, bool, error)
	ReleaseConversationRoute(context.Context, ConversationRouteClaim) error
}
