package app

import (
	"context"

	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
)

// ConversationResultReadReceipt identifies one published Task result the
// authenticated Task initiator reports as read. The server resolves the exact
// publication digest and message anchor.
type ConversationResultReadReceipt struct {
	ConversationID string `json:"conversation_id"`
	TaskID         string `json:"task_id"`
	TaskRevision   *int64 `json:"task_revision"`
	MessageID      string `json:"message_id"`
}

func (v ConversationResultReadReceipt) Valid() bool {
	return domain.ValidConversationID(v.ConversationID) && domain.ValidTaskID(v.TaskID) &&
		domain.ValidMessageID(v.MessageID) && v.TaskRevision != nil &&
		*v.TaskRevision >= 0 && *v.TaskRevision <= 1<<53-1
}

type ConversationResultReadReceiptStore interface {
	RecordConversationResultReadReceipt(context.Context, string, ConversationResultReadReceipt) (matched, recorded bool, err error)
}

type ConversationResultReadReceiptService struct {
	store ConversationResultReadReceiptStore
}

func NewConversationResultReadReceiptService(store ConversationResultReadReceiptStore) (*ConversationResultReadReceiptService, error) {
	if store == nil {
		return nil, domain.NewError(domain.CodeInvalidArgument, "conversation result read receipt store is required")
	}
	return &ConversationResultReadReceiptService{store: store}, nil
}

func (s *ConversationResultReadReceiptService) Record(ctx context.Context, principal identity.Principal,
	receipt ConversationResultReadReceipt) (matched, recorded bool, err error) {
	if s == nil || s.store == nil {
		return false, false, domain.NewError(domain.CodeUnsupported, "conversation result read receipts are unavailable")
	}
	if err := validateConversationPrincipal(principal, identity.ScopeTaskRead); err != nil {
		return false, false, err
	}
	if !receipt.Valid() {
		return false, false, domain.InvalidArgument("receipt", "conversation result read receipt is invalid")
	}
	return s.store.RecordConversationResultReadReceipt(ctx, principal.UserID, receipt)
}
