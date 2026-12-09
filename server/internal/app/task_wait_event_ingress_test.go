package app

import (
	"context"
	"errors"
	"testing"

	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
)

type taskWaitEventIngressAuthorizerStub struct {
	version int64
	err     error
	called  bool
	request TaskWaitEventIngressRequest
}

func (s *taskWaitEventIngressAuthorizerStub) AuthorizeTaskWaitEvent(_ context.Context, request TaskWaitEventIngressRequest) (int64, error) {
	s.called = true
	s.request = request
	return s.version, s.err
}

type taskWaitEventIngressStoreStub struct {
	event    task.TaskWaitEvent
	accepted bool
	err      error
	calls    int
}

func (s *taskWaitEventIngressStoreStub) RecordTaskWaitEvent(_ context.Context, event task.TaskWaitEvent) (bool, error) {
	s.calls++
	s.event = event
	return s.accepted, s.err
}

func validTaskWaitEventIngressRequest() TaskWaitEventIngressRequest {
	return TaskWaitEventIngressRequest{
		TaskID: "q1234567", OwnerID: "u1234567", TaskRevision: 4, WaitSequence: 2,
		EventID: "o1234567", EventType: "workspace_changed", SourceKind: task.TaskWaitEventSourceWebhook,
		SourceID: "e1234567", SourceAuthorizationVersion: 3,
	}
}

func TestTaskWaitEventIngressBindsSourceAndCurrentTaskAuthorization(t *testing.T) {
	authorizer := &taskWaitEventIngressAuthorizerStub{version: 8}
	store := &taskWaitEventIngressStoreStub{accepted: true}
	ingress, err := NewTaskWaitEventIngress(authorizer, store)
	if err != nil {
		t.Fatal(err)
	}
	request := validTaskWaitEventIngressRequest()
	accepted, err := ingress.Record(context.Background(), request)
	if err != nil || !accepted {
		t.Fatalf("Record() = accepted %t, err %v", accepted, err)
	}
	if !authorizer.called || authorizer.request != request || store.calls != 1 {
		t.Fatalf("authorizer/store calls = %#v / %d", authorizer, store.calls)
	}
	want := task.TaskWaitEvent{
		TaskID: request.TaskID, OwnerID: request.OwnerID, TaskRevision: request.TaskRevision,
		TaskAuthorizationVersion: 8, WaitSequence: request.WaitSequence, EventID: request.EventID,
		EventType: request.EventType, SourceKind: request.SourceKind, SourceID: request.SourceID,
		SourceAuthorizationVersion: request.SourceAuthorizationVersion,
	}
	if store.event != want {
		t.Fatalf("recorded event = %#v, want %#v", store.event, want)
	}
}

func TestTaskWaitEventIngressRejectsInvalidOrUnauthorizedRequestsBeforeWrite(t *testing.T) {
	denied := errors.New("source is disabled")
	tests := []struct {
		name       string
		request    TaskWaitEventIngressRequest
		version    int64
		authorizer error
		wantCode   domain.ErrorCode
	}{
		{name: "invalid identity", request: TaskWaitEventIngressRequest{}, version: 1, wantCode: domain.CodeInvalidArgument},
		{name: "external timer", request: func() TaskWaitEventIngressRequest {
			request := validTaskWaitEventIngressRequest()
			request.SourceKind, request.SourceID, request.EventType = task.TaskWaitEventSourceTimer, "internal-step-recheck", "recheck_due"
			return request
		}(), version: 1, wantCode: domain.CodeInvalidArgument},
		{name: "unauthorized source", request: validTaskWaitEventIngressRequest(), version: 0, authorizer: denied, wantCode: domain.CodeInternal},
		{name: "stale wait authorization", request: validTaskWaitEventIngressRequest(), version: 0, wantCode: domain.CodeConflict},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			authorizer := &taskWaitEventIngressAuthorizerStub{version: test.version, err: test.authorizer}
			store := &taskWaitEventIngressStoreStub{accepted: true}
			ingress, err := NewTaskWaitEventIngress(authorizer, store)
			if err != nil {
				t.Fatal(err)
			}
			_, err = ingress.Record(context.Background(), test.request)
			if err == nil || domain.CodeOf(err) != test.wantCode {
				t.Fatalf("Record() error = %v, want code %q", err, test.wantCode)
			}
			if store.calls != 0 {
				t.Fatalf("unauthorized or invalid event reached Store %d times", store.calls)
			}
			if test.wantCode == domain.CodeInvalidArgument && authorizer.called {
				t.Fatal("invalid event was sent to the authorizer")
			}
		})
	}
}

func TestNewTaskWaitEventIngressRequiresAuthorizationAndStorage(t *testing.T) {
	store := &taskWaitEventIngressStoreStub{}
	authorizer := &taskWaitEventIngressAuthorizerStub{version: 1}
	if _, err := NewTaskWaitEventIngress(nil, store); err == nil {
		t.Fatal("constructor accepted a missing authorizer")
	}
	if _, err := NewTaskWaitEventIngress(authorizer, nil); err == nil {
		t.Fatal("constructor accepted a missing store")
	}
}
