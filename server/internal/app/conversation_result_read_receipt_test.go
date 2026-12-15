package app

import (
	"context"
	"testing"

	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
)

type conversationResultReadReceiptStoreStub struct {
	actorID  string
	receipt  ConversationResultReadReceipt
	matched  bool
	recorded bool
	calls    int
	err      error
}

func (s *conversationResultReadReceiptStoreStub) RecordConversationResultReadReceipt(_ context.Context, actorID string,
	receipt ConversationResultReadReceipt) (bool, bool, error) {
	s.calls++
	s.actorID, s.receipt = actorID, receipt
	return s.matched, s.recorded, s.err
}

func TestConversationResultReadReceiptServiceValidatesActorAndReceipt(t *testing.T) {
	store := &conversationResultReadReceiptStoreStub{matched: true, recorded: true}
	service, err := NewConversationResultReadReceiptService(store)
	if err != nil {
		t.Fatal(err)
	}
	revision := int64(3)
	receipt := ConversationResultReadReceipt{ConversationID: "c1234567", TaskID: "q1234567", TaskRevision: &revision, MessageID: "m1234567"}
	principal := identity.Principal{UserID: "u1234567", Role: identity.RoleUser, Kind: identity.KindSession, TokenID: "t1234567"}
	matched, recorded, err := service.Record(context.Background(), principal, receipt)
	if err != nil || !matched || !recorded || store.calls != 1 || store.actorID != principal.UserID || store.receipt.MessageID != receipt.MessageID {
		t.Fatalf("valid result read receipt = %t/%t err=%v store=%+v", matched, recorded, err, store)
	}
	principal.Kind, principal.ClientInstallationID = identity.KindAPIKey, ""
	if _, _, err := service.Record(context.Background(), principal, receipt); domain.CodeOf(err) != domain.CodeForbidden || store.calls != 1 {
		t.Fatalf("receipt without TaskRead scope = %v calls=%d", err, store.calls)
	}
	principal.Kind = identity.KindSession
	receipt.TaskRevision = nil
	if _, _, err := service.Record(context.Background(), principal, receipt); domain.CodeOf(err) != domain.CodeInvalidArgument || store.calls != 1 {
		t.Fatalf("receipt without revision = %v calls=%d", err, store.calls)
	}
}

func TestConversationResultReadReceiptValidation(t *testing.T) {
	revision := int64(0)
	valid := ConversationResultReadReceipt{ConversationID: "c1234567", TaskID: "q1234567", TaskRevision: &revision, MessageID: "m1234567"}
	if !valid.Valid() {
		t.Fatal("valid result read receipt was rejected")
	}
	for name, mutate := range map[string]func(*ConversationResultReadReceipt){
		"missing conversation": func(value *ConversationResultReadReceipt) { value.ConversationID = "" },
		"missing task":         func(value *ConversationResultReadReceipt) { value.TaskID = "" },
		"missing revision":     func(value *ConversationResultReadReceipt) { value.TaskRevision = nil },
		"negative revision":    func(value *ConversationResultReadReceipt) { invalid := int64(-1); value.TaskRevision = &invalid },
		"missing message":      func(value *ConversationResultReadReceipt) { value.MessageID = "" },
	} {
		t.Run(name, func(t *testing.T) {
			value := valid
			mutate(&value)
			if value.Valid() {
				t.Fatal("invalid result read receipt was accepted")
			}
		})
	}
}
