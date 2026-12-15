package app

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/notification"
	"morde/server/internal/domain/task"
)

type notificationStoreFake struct {
	events           []notification.TaskEvent
	sourceEvents     []notification.SourceEvent
	page             NotificationPage
	updates          NotificationUpdatePage
	marked           notification.Notification
	listEventsErr    error
	consumeErr       error
	sourceEventsErr  error
	sourceConsumeErr error
	listErr          error
	updatesErr       error
	markErr          error
	limit            int32
	ownerID          string
	pageRequest      PageRequest
	updateRequest    PageRequest
	unreadOnly       bool
	markedOwner      string
	markedID         string
	consumed         []notification.TaskEvent
	effects          []notification.EventEffect
	sourceConsumed   []notification.SourceEvent
	sourceNotices    []notification.Notification
}

func (s *notificationStoreFake) ListUnprocessedNotificationEvents(_ context.Context, limit int32) ([]notification.TaskEvent, error) {
	s.limit = limit
	return append([]notification.TaskEvent(nil), s.events...), s.listEventsErr
}

func (s *notificationStoreFake) ConsumeTaskNotificationEvent(_ context.Context, event notification.TaskEvent, value *notification.Notification, closePending bool) (bool, error) {
	if s.consumeErr != nil {
		return false, s.consumeErr
	}
	s.consumed = append(s.consumed, event)
	s.effects = append(s.effects, notification.EventEffect{Notification: value, ClosePending: closePending})
	return true, nil
}

func (s *notificationStoreFake) ListUnprocessedNotificationSourceEvents(_ context.Context, _ int32) ([]notification.SourceEvent, error) {
	return append([]notification.SourceEvent(nil), s.sourceEvents...), s.sourceEventsErr
}

func (s *notificationStoreFake) ConsumeNotificationSourceEvent(_ context.Context, event notification.SourceEvent, value notification.Notification) (bool, error) {
	if s.sourceConsumeErr != nil {
		return false, s.sourceConsumeErr
	}
	s.sourceConsumed = append(s.sourceConsumed, event)
	s.sourceNotices = append(s.sourceNotices, value)
	return true, nil
}

func (s *notificationStoreFake) ListNotifications(_ context.Context, ownerID string, unreadOnly bool, page PageRequest) (NotificationPage, error) {
	s.ownerID, s.unreadOnly, s.pageRequest = ownerID, unreadOnly, page
	return s.page, s.listErr
}

func (s *notificationStoreFake) ListNotificationUpdates(_ context.Context, ownerID string, page PageRequest) (NotificationUpdatePage, error) {
	s.ownerID, s.updateRequest = ownerID, page
	return s.updates, s.updatesErr
}

func (s *notificationStoreFake) MarkNotificationRead(_ context.Context, ownerID, id string) (notification.Notification, error) {
	s.markedOwner, s.markedID = ownerID, id
	return s.marked, s.markErr
}

func notificationPrincipal(kind identity.Kind) identity.Principal {
	return identity.Principal{UserID: "u1234567", Role: identity.RoleUser, Kind: kind, TokenID: "t1234567"}
}

func TestNotificationServiceProcessesTaskEventsWithoutCopyingPayload(t *testing.T) {
	created := time.Now().UTC()
	store := &notificationStoreFake{events: []notification.TaskEvent{
		{OwnerID: "u1234567", TaskID: "q1234567", Sequence: 3, Type: "task.result", Payload: []byte(`{"result":"private result"}`), TaskStatus: task.StatusCompleted, NotificationEnabled: true, CreatedAt: created},
		{OwnerID: "u1234567", TaskID: "q2234567", Sequence: 4, Type: "task.waiting_user", Payload: []byte(`{"detail":{"pending_request_id":"r1234567","pending_request_version":2,"pending_request_kind":"approval","approval":{"content":"private content"}}}`), TaskStatus: task.StatusWaitingUser, NotificationEnabled: true, CreatedAt: created},
		{OwnerID: "u1234567", TaskID: "q3234567", Sequence: 5, Type: "task.step_waiting_user", Payload: []byte(`{"detail":{"clarification_id":"r7654321","clarification_version":3}}`), TaskStatus: task.StatusRunning, NotificationEnabled: true, CreatedAt: created},
		{OwnerID: "u1234567", TaskID: "q4234567", Sequence: 6, Type: "task.response", Payload: []byte(`{"decision":"approve"}`), TaskStatus: task.StatusQueued, CreatedAt: created},
	}}
	service, err := NewNotificationService(store)
	if err != nil {
		t.Fatal(err)
	}
	processed, err := service.ProcessPending(context.Background(), 25)
	if err != nil || processed != 4 || store.limit != 25 {
		t.Fatalf("ProcessPending() = %d, %v; limit=%d", processed, err, store.limit)
	}
	if len(store.effects) != 4 || store.effects[0].Notification == nil || store.effects[0].Notification.Kind != notification.KindCompleted ||
		store.effects[1].Notification == nil || store.effects[1].Notification.Kind != notification.KindApprovalRequired ||
		!store.effects[1].Notification.Actionable || store.effects[2].Notification == nil ||
		store.effects[2].Notification.Kind != notification.KindClarification || !store.effects[2].Notification.Actionable ||
		store.effects[3].Notification != nil || !store.effects[3].ClosePending {
		t.Fatalf("processed effects = %#v", store.effects)
	}
	if got := store.effects[1].Notification.Summary; got == "" || got == "private content" || got == "private result" {
		t.Fatalf("unsafe summary = %q", got)
	}
}

func TestNotificationServiceIncrementalUsesBoundedAccountScopedPage(t *testing.T) {
	store := &notificationStoreFake{updates: NotificationUpdatePage{Cursor: "next"}}
	service, err := NewNotificationService(store)
	if err != nil {
		t.Fatal(err)
	}
	page, err := service.Incremental(context.Background(), notificationPrincipal(identity.KindSession), PageRequest{Cursor: "resume"})
	if err != nil || page.Cursor != "next" || page.Items == nil || store.ownerID != "u1234567" ||
		store.updateRequest.Limit != defaultNotificationPageSize || store.updateRequest.Cursor != "resume" {
		t.Fatalf("incremental notification page=%#v err=%v request=%#v owner=%q", page, err, store.updateRequest, store.ownerID)
	}
	if _, err := service.Incremental(context.Background(), notificationPrincipal(identity.KindAPIKey), PageRequest{}); domain.CodeOf(err) != domain.CodeForbidden {
		t.Fatalf("API key incremental notification access = %v; want forbidden", err)
	}
	if _, err := service.Incremental(context.Background(), notificationPrincipal(identity.KindSession), PageRequest{Limit: maxNotificationPageSize + 1}); domain.CodeOf(err) != domain.CodeInvalidArgument {
		t.Fatalf("oversized incremental notification page = %v; want invalid argument", err)
	}
}

func TestNotificationServiceRetriesStoreErrors(t *testing.T) {
	wantErr := errors.New("database unavailable")
	store := &notificationStoreFake{
		events:     []notification.TaskEvent{{OwnerID: "u1234567", TaskID: "q1234567", Sequence: 1, Type: "task.result", Payload: []byte(`{}`), TaskStatus: task.StatusCompleted, NotificationEnabled: true, CreatedAt: time.Now()}},
		consumeErr: wantErr,
	}
	service, err := NewNotificationService(store)
	if err != nil {
		t.Fatal(err)
	}
	processed, err := service.ProcessPending(context.Background(), 1)
	if processed != 0 || !errors.Is(err, wantErr) {
		t.Fatalf("ProcessPending() = %d, %v", processed, err)
	}
	if _, err := service.ProcessPending(context.Background(), 101); domain.CodeOf(err) != domain.CodeInvalidArgument {
		t.Fatalf("out of range batch error = %v", err)
	}
}

func TestNotificationServiceConsumesUnsubscribedEventsWithoutCreatingNotice(t *testing.T) {
	store := &notificationStoreFake{events: []notification.TaskEvent{{
		OwnerID: "u1234567", TaskID: "q1234567", Sequence: 2, Type: "task.result",
		Payload: []byte(`{"status":"completed"}`), TaskStatus: task.StatusCompleted,
		NotificationEnabled: false, CreatedAt: time.Now(),
	}}}
	service, err := NewNotificationService(store)
	if err != nil {
		t.Fatal(err)
	}
	processed, err := service.ProcessPending(context.Background(), 1)
	if err != nil || processed != 1 || len(store.effects) != 1 || store.effects[0].Notification != nil || !store.effects[0].ClosePending {
		t.Fatalf("unsubscribed result processing = %d effects %#v err=%v", processed, store.effects, err)
	}
}

func TestNotificationServiceConsumesGoalProjectAndMonitorSourceEventsWithoutCopyingContent(t *testing.T) {
	created := time.Now().UTC()
	store := &notificationStoreFake{sourceEvents: []notification.SourceEvent{
		{ID: 1, RecipientID: "u1234567", SourceKind: notification.SourceGoal, SourceID: "goal-1", SourceVersion: 2,
			Kind: notification.KindGoalStepBlocked, CreatedAt: created},
		{ID: 2, RecipientID: "u2234567", SourceKind: notification.SourceProjectWorkItem, SourceID: "j9234567", SourceVersion: 4,
			ProjectID: "j1234567", Kind: notification.KindProjectItemDelivered, CreatedAt: created},
		{ID: 3, RecipientID: "u1234567", SourceKind: notification.SourceMonitor, SourceID: "n1234567", SourceVersion: 5,
			Kind: notification.KindMonitorSatisfied, CreatedAt: created},
	}}
	service, err := NewNotificationService(store)
	if err != nil {
		t.Fatal(err)
	}
	processed, err := service.ProcessPending(context.Background(), 3)
	if err != nil || processed != 3 || len(store.sourceNotices) != 3 {
		t.Fatalf("ProcessPending() = %d, %v; notices=%#v", processed, err, store.sourceNotices)
	}
	if store.sourceNotices[0].Summary != "目标步骤遇到阻塞" || store.sourceNotices[1].Summary != "项目工作项已交付" ||
		store.sourceNotices[0].SourceID != "goal-1" || store.sourceNotices[1].ProjectID != "j1234567" ||
		store.sourceNotices[2].Summary != "条件监控已满足" || store.sourceNotices[2].SourceKind != notification.SourceMonitor ||
		store.sourceNotices[2].OwnerID != "u1234567" || store.sourceNotices[2].TaskID != "" ||
		store.sourceNotices[0].TaskID != "" || store.sourceNotices[1].TaskID != "" {
		t.Fatalf("source notifications contain incorrect identity or content: %#v", store.sourceNotices)
	}
}

func TestNotificationServiceListsAndMarksReadForSessionOwner(t *testing.T) {
	value := notification.Notification{ID: "n1234567", OwnerID: "u1234567", TaskID: "q1234567", EventSequence: 1,
		Kind: notification.KindCompleted, Summary: "任务已完成", CreatedAt: time.Now()}
	store := &notificationStoreFake{page: NotificationPage{Items: []notification.Notification{value}}, marked: value}
	service, err := NewNotificationService(store)
	if err != nil {
		t.Fatal(err)
	}
	page, err := service.List(context.Background(), notificationPrincipal(identity.KindSession), true, PageRequest{})
	if err != nil || !reflect.DeepEqual(page.Items, []notification.Notification{value}) || store.ownerID != "u1234567" || !store.unreadOnly || store.pageRequest.Limit != defaultNotificationPageSize {
		t.Fatalf("List() = %#v, %v; owner=%q page=%#v", page, err, store.ownerID, store.pageRequest)
	}
	read, err := service.MarkRead(context.Background(), notificationPrincipal(identity.KindSession), value.ID)
	if err != nil || read.ID != value.ID || store.markedOwner != "u1234567" || store.markedID != value.ID {
		t.Fatalf("MarkRead() = %#v, %v; owner=%q id=%q", read, err, store.markedOwner, store.markedID)
	}
	if _, err := service.List(context.Background(), notificationPrincipal(identity.KindAPIKey), false, PageRequest{}); domain.CodeOf(err) != domain.CodeForbidden {
		t.Fatalf("API Key was allowed to list notifications: %v", err)
	}
	if _, err := service.MarkRead(context.Background(), notificationPrincipal(identity.KindSession), "bad"); domain.CodeOf(err) != domain.CodeNotFound || store.markedID != value.ID {
		t.Fatalf("invalid ID error=%v, store ID=%q", err, store.markedID)
	}
}

func TestNotificationServiceRejectsInvalidPageAndContext(t *testing.T) {
	service, err := NewNotificationService(&notificationStoreFake{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.List(context.Background(), notificationPrincipal(identity.KindSession), false, PageRequest{Limit: 101}); domain.CodeOf(err) != domain.CodeInvalidArgument {
		t.Fatalf("invalid page error = %v", err)
	}
}
