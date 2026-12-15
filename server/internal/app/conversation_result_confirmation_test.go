package app

import (
	"context"
	"testing"

	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
)

type conversationResultConfirmationStoreStub struct {
	actorID      string
	confirmation ConversationResultConfirmation
	matched      bool
	recorded     bool
	calls        int
}

func (s *conversationResultConfirmationStoreStub) RecordConversationResultConfirmation(_ context.Context, actorID string,
	confirmation ConversationResultConfirmation) (bool, bool, error) {
	s.calls++
	s.actorID, s.confirmation = actorID, confirmation
	return s.matched, s.recorded, nil
}

func TestConversationResultConfirmationServiceRequiresExplicitAuthorizedConfirmation(t *testing.T) {
	store := &conversationResultConfirmationStoreStub{matched: true, recorded: true}
	service, err := NewConversationResultConfirmationService(store)
	if err != nil {
		t.Fatal(err)
	}
	revision := int64(3)
	confirmation := ConversationResultConfirmation{ConversationID: "c1234567", TaskID: "q1234567",
		TaskRevision: &revision, MessageID: "m1234567"}
	principal := identity.Principal{UserID: "u1234567", Role: identity.RoleUser, Kind: identity.KindSession, TokenID: "t1234567"}
	matched, recorded, err := service.Confirm(context.Background(), principal, confirmation)
	if err != nil || !matched || !recorded || store.calls != 1 || store.actorID != principal.UserID ||
		store.confirmation.MessageID != confirmation.MessageID {
		t.Fatalf("valid result confirmation = %t/%t err=%v store=%+v", matched, recorded, err, store)
	}
	principal.Kind, principal.ClientInstallationID = identity.KindAPIKey, ""
	if _, _, err := service.Confirm(context.Background(), principal, confirmation); domain.CodeOf(err) != domain.CodeForbidden || store.calls != 1 {
		t.Fatalf("confirmation without TaskRead scope = %v calls=%d", err, store.calls)
	}
	principal.Kind = identity.KindSession
	confirmation.TaskRevision = nil
	if _, _, err := service.Confirm(context.Background(), principal, confirmation); domain.CodeOf(err) != domain.CodeInvalidArgument || store.calls != 1 {
		t.Fatalf("confirmation without revision = %v calls=%d", err, store.calls)
	}
}

func TestConversationResultConfirmationValidation(t *testing.T) {
	revision := int64(0)
	valid := ConversationResultConfirmation{ConversationID: "c1234567", TaskID: "q1234567", TaskRevision: &revision, MessageID: "m1234567"}
	if !valid.Valid() {
		t.Fatal("valid result confirmation was rejected")
	}
	for name, mutate := range map[string]func(*ConversationResultConfirmation){
		"missing conversation": func(value *ConversationResultConfirmation) { value.ConversationID = "" },
		"missing task":         func(value *ConversationResultConfirmation) { value.TaskID = "" },
		"missing revision":     func(value *ConversationResultConfirmation) { value.TaskRevision = nil },
		"negative revision":    func(value *ConversationResultConfirmation) { invalid := int64(-1); value.TaskRevision = &invalid },
		"missing message":      func(value *ConversationResultConfirmation) { value.MessageID = "" },
	} {
		t.Run(name, func(t *testing.T) {
			value := valid
			mutate(&value)
			if value.Valid() {
				t.Fatal("invalid result confirmation was accepted")
			}
		})
	}
}
