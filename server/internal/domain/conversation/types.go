package conversation

import (
	"time"

	"morde/server/internal/domain/task"
)

type Role string

const (
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
)

type MessageKind string

const (
	MessageKindTaskStartPlan MessageKind = "task_start_plan"
	MessageKindTaskProgress  MessageKind = "task_progress"
)

type DeliveryStatus string

const (
	DeliveryPending DeliveryStatus = "pending"
	DeliveryApplied DeliveryStatus = "applied"
	DeliveryUnknown DeliveryStatus = "unknown"
)

func (s DeliveryStatus) Valid() bool {
	switch s {
	case DeliveryPending, DeliveryApplied, DeliveryUnknown:
		return true
	default:
		return false
	}
}

type OutputStatus string

const (
	OutputStreaming   OutputStatus = "streaming"
	OutputInterrupted OutputStatus = "interrupted"
	OutputCompleted   OutputStatus = "completed"
)

func (s OutputStatus) Valid() bool {
	switch s {
	case OutputStreaming, OutputInterrupted, OutputCompleted:
		return true
	default:
		return false
	}
}

// RoutingStatus describes server-side processing after a message was accepted.
// It is independent of delivery to the Agent and of client-side send state.
type RoutingStatus string

type RoutingFailureReason string

func (r RoutingFailureReason) Valid() bool {
	switch r {
	case "model_unavailable", "runtime_unavailable", "routing_context_unavailable", "routing_action_unavailable", "message_too_long", "partial_reply_interrupted", "privacy_context_reset_required":
		return true
	default:
		return false
	}
}

const (
	RoutingPending           RoutingStatus = "pending"
	RoutingProcessing        RoutingStatus = "processing"
	RoutingRouted            RoutingStatus = "routed"
	RoutingWaitingUser       RoutingStatus = "waiting_user"
	RoutingWaitingAdjustment RoutingStatus = "waiting_adjustment"
	RoutingFailed            RoutingStatus = "failed"
	RoutingPartial           RoutingStatus = "partial"
	RoutingCancelRequested   RoutingStatus = "cancel_requested"
	RoutingCancelled         RoutingStatus = "cancelled"
)

func (s RoutingStatus) Valid() bool {
	switch s {
	case RoutingPending, RoutingProcessing, RoutingRouted, RoutingWaitingUser, RoutingWaitingAdjustment, RoutingFailed,
		RoutingPartial, RoutingCancelRequested, RoutingCancelled:
		return true
	default:
		return false
	}
}

type Conversation struct {
	ID              string
	OwnerID         string
	ProjectID       string
	HostID          string
	ModelID         string
	Title           string
	MessageSequence int64
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

type Message struct {
	ID                        string
	ConversationID            string
	OwnerID                   string
	ActorID                   string
	Role                      Role
	MessageKind               MessageKind
	Content                   string
	TaskID                    string
	DuplicateOfMessageID      string
	RelatedTaskID             string
	AttachmentIDs             []string
	ClientMessageID           string
	ResponseMode              string
	RoutingStatus             RoutingStatus
	RoutingFailureReason      RoutingFailureReason
	AgentAcknowledged         bool
	ToolActivity              *ToolActivity
	Sources                   []MessageSource
	ModelID                   string
	Sequence                  int64
	SourceKind                string
	SourceExchangeID          string
	RequestedConversationID   string
	DeliveryStatus            DeliveryStatus
	OutputStatus              OutputStatus
	OutputTaskRevision        *int64
	OutputResultEventSequence *int64
	VariantGroupID            string
	VariantVersion            int64
	VariantAction             string
	VariantOperationID        string
	CreatedAt                 time.Time
}

// ToolActivity exposes only the short-lived web operation associated with a
// user message. The internal Task identity remains private.
type ToolActivity struct {
	Tool   string          `json:"tool"`
	Status task.StepStatus `json:"status"`
}

func (value ToolActivity) Valid() bool {
	if value.Tool != "web_search" && value.Tool != "web_read" {
		return false
	}
	switch value.Status {
	case task.StepQueued, task.StepRunning, task.StepWaitingUser, task.StepSucceeded, task.StepFailed, task.StepCancelled, task.StepUnknown:
		return true
	default:
		return false
	}
}

// MessageSource identifies the exact Task result included in a combined reply.
type MessageSource struct {
	UserMessageID string `json:"user_message_id"`
	TaskID        string `json:"task_id"`
	TaskRevision  int64  `json:"task_revision"`
	EventSequence int64  `json:"event_sequence"`
	Content       string `json:"content"`
}
