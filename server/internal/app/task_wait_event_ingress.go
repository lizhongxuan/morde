package app

import (
	"context"
	"errors"

	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
)

// TaskWaitEventIngressRequest identifies an event source and the exact wait it
// may wake. The source authorizer resolves the current Task authorization
// version from that wait; callers cannot choose the version themselves.
type TaskWaitEventIngressRequest struct {
	TaskID                     string
	OwnerID                    string
	TaskRevision               int64
	WaitSequence               int64
	EventID                    string
	EventType                  string
	SourceKind                 task.TaskWaitEventSourceKind
	SourceID                   string
	SourceAuthorizationVersion int64
}

type TaskWaitEventIngressAuthorizer interface {
	AuthorizeTaskWaitEvent(context.Context, TaskWaitEventIngressRequest) (int64, error)
}

type TaskWaitEventIngressStore interface {
	RecordTaskWaitEvent(context.Context, task.TaskWaitEvent) (bool, error)
}

type TaskWaitEventIngress struct {
	authorizer TaskWaitEventIngressAuthorizer
	store      TaskWaitEventIngressStore
}

func NewTaskWaitEventIngress(authorizer TaskWaitEventIngressAuthorizer, store TaskWaitEventIngressStore) (*TaskWaitEventIngress, error) {
	if authorizer == nil || store == nil {
		return nil, errors.New("task wait event authorizer and store are required")
	}
	return &TaskWaitEventIngress{authorizer: authorizer, store: store}, nil
}

// Record admits an event only after the source authorizer confirms its binding
// to this owner, Task revision, wait, and event type. The Store then checks the
// current source authorization version, Task authorization, and wait state in
// the same write transaction. Source configuration services must update their
// authorization row in that transaction when enabling, rotating, or revoking.
func (s *TaskWaitEventIngress) Record(ctx context.Context, request TaskWaitEventIngressRequest) (bool, error) {
	if s == nil || s.authorizer == nil || s.store == nil {
		return false, domain.NewError(domain.CodeUnsupported, "Task wait event ingress is unavailable")
	}
	if err := validateTaskWaitEventIngressRequest(request); err != nil {
		return false, domain.InvalidArgument("task_wait_event", "Task wait event is invalid")
	}
	authorizationVersion, err := s.authorizer.AuthorizeTaskWaitEvent(ctx, request)
	if err != nil {
		return false, err
	}
	if authorizationVersion < 1 {
		return false, domain.NewError(domain.CodeConflict, "Task wait authorization is no longer current")
	}
	return s.store.RecordTaskWaitEvent(ctx, task.TaskWaitEvent{
		TaskID: request.TaskID, OwnerID: request.OwnerID, TaskRevision: request.TaskRevision,
		TaskAuthorizationVersion: authorizationVersion, WaitSequence: request.WaitSequence,
		EventID: request.EventID, EventType: request.EventType, SourceKind: request.SourceKind,
		SourceID: request.SourceID, SourceAuthorizationVersion: request.SourceAuthorizationVersion,
	})
}

func validateTaskWaitEventIngressRequest(request TaskWaitEventIngressRequest) error {
	if request.SourceKind == task.TaskWaitEventSourceTimer {
		return domain.NewError(domain.CodeForbidden, "timer events are managed by the server")
	}
	event := task.TaskWaitEvent{
		TaskID: request.TaskID, OwnerID: request.OwnerID, TaskRevision: request.TaskRevision,
		TaskAuthorizationVersion: 1, WaitSequence: request.WaitSequence, EventID: request.EventID,
		EventType: request.EventType, SourceKind: request.SourceKind, SourceID: request.SourceID,
		SourceAuthorizationVersion: request.SourceAuthorizationVersion,
	}
	return event.Validate()
}
