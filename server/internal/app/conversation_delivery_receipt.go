package app

import "morde/server/internal/domain"

// ConversationDeliveryReceipt is an observation that a persisted message was
// applied by a foreground client, not a read receipt or a Task transition.
type ConversationDeliveryReceipt struct {
	ConversationID string `json:"conversation_id"`
	TaskID         string `json:"task_id"`
	TaskRevision   *int64 `json:"task_revision"`
	MessageID      string `json:"message_id"`
	Surface        string `json:"surface"`
}

func (v ConversationDeliveryReceipt) Valid() bool {
	return domain.ValidConversationID(v.ConversationID) && domain.ValidTaskID(v.TaskID) &&
		domain.ValidMessageID(v.MessageID) && v.TaskRevision != nil && *v.TaskRevision >= 0 && *v.TaskRevision <= 1<<53-1 &&
		(v.Surface == "pc" || v.Surface == "ios")
}
