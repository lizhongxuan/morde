package app

import (
	"context"

	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
)

// ConversationResultConfirmation binds an explicit user acknowledgement to a
// published final Task message. It is independent of delivery and read receipts.
type ConversationResultConfirmation struct {
	ConversationID string `json:"conversation_id"`
	TaskID         string `json:"task_id"`
	TaskRevision   *int64 `json:"task_revision"`
	MessageID      string `json:"message_id"`
}

func (v ConversationResultConfirmation) Valid() bool {
	return domain.ValidConversationID(v.ConversationID) && domain.ValidTaskID(v.TaskID) &&
		domain.ValidMessageID(v.MessageID) && v.TaskRevision != nil &&
		*v.TaskRevision >= 0 && *v.TaskRevision <= 1<<53-1
}

type ConversationResultConfirmationStore interface {
	RecordConversationResultConfirmation(context.Context, string, ConversationResultConfirmation) (matched, recorded bool, err error)
}

type ConversationResultConfirmationService struct {
	store ConversationResultConfirmationStore
}

func NewConversationResultConfirmationService(store ConversationResultConfirmationStore) (*ConversationResultConfirmationService, error) {
	if store == nil {
		return nil, domain.NewError(domain.CodeInvalidArgument, "conversation result confirmation store is required")
	}
	return &ConversationResultConfirmationService{store: store}, nil
}

func (s *ConversationResultConfirmationService) Confirm(ctx context.Context, principal identity.Principal,
	confirmation ConversationResultConfirmation) (matched, recorded bool, err error) {
	if s == nil || s.store == nil {
		return false, false, domain.NewError(domain.CodeUnsupported, "conversation result confirmations are unavailable")
	}
	if err := validateConversationPrincipal(principal, identity.ScopeTaskRead); err != nil {
		return false, false, err
	}
	if !confirmation.Valid() {
		return false, false, domain.InvalidArgument("confirmation", "conversation result confirmation is invalid")
	}
	return s.store.RecordConversationResultConfirmation(ctx, principal.UserID, confirmation)
}
