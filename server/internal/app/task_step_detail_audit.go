package app

import (
	"context"
	"fmt"

	"morde/server/internal/domain"
	"morde/server/internal/domain/audit"
	"morde/server/internal/domain/identity"
)

// The store atomically rechecks the exact ciphertext and records its read so
// an expiry transaction cannot win between decryption and disclosure.
type taskStepDetailReadConfirmer interface {
	ConfirmTaskStepDetailRead(context.Context, identity.Principal, string, string, []byte, string) (bool, error)
}

func (s *TaskService) auditTaskStepDetailRead(ctx context.Context, principal identity.Principal, taskID, stepID string) error {
	writer, ok := s.store.(interface {
		WriteAudit(context.Context, audit.Entry) error
	})
	if !ok {
		return domain.NewError(domain.CodeInternal, "task step detail read audit is unavailable")
	}
	err := writer.WriteAudit(ctx, audit.Entry{
		ActorID: principal.UserID, ActorKind: audit.ActorKind(principal.Kind), Action: audit.ActionTaskStepDetailRead,
		Target: taskID, Detail: map[string]any{"step_id": stepID},
	})
	if err != nil {
		return fmt.Errorf("audit task step detail read: %w", err)
	}
	return nil
}
