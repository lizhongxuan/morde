package app

import (
	"errors"
	"testing"

	"morde/server/internal/domain"
)

func TestMainAgentReplyBlockRequiresSpecificEvidence(t *testing.T) {
	for _, err := range []error{
		ErrMainAgentReplySnapshotChanged,
		domain.NewError(domain.CodeConflict, "a Task changed"),
		domain.NewError(domain.CodeInvalidState, "a model response is incomplete"),
		domain.NewError(domain.CodeUnauthenticated, "a provider rejected a credential"),
	} {
		if reason, blocked := MainAgentReplyBlockReasonForError(err); blocked {
			t.Fatalf("ordinary error permanently blocked the conversation: reason=%q err=%v", reason, err)
		}
	}
	for _, item := range []struct {
		err    error
		reason MainAgentReplyBlockReason
	}{
		{ErrMainAgentReplyPrivacyChanged, MainAgentReplyPrivacyChanged},
		{ErrMainAgentReplyAuthorizationChanged, MainAgentReplyAuthorizationChanged},
		{ErrMainAgentReplyIntegrityInvalid, MainAgentReplyIntegrityInvalid},
	} {
		if reason, blocked := MainAgentReplyBlockReasonForError(errors.Join(errors.New("context"), item.err)); !blocked || reason != item.reason {
			t.Fatalf("specific privacy evidence was not blocked: reason=%q blocked=%t", reason, blocked)
		}
	}
	if reason, blocked := MainAgentReplyBlockReasonForError(errors.Join(ErrMainAgentReplySnapshotChanged, ErrMainAgentReplyPrivacyChanged)); !blocked || reason != MainAgentReplyPrivacyChanged {
		t.Fatalf("privacy revocation was hidden by a concurrent snapshot conflict: reason=%q blocked=%t", reason, blocked)
	}
}
