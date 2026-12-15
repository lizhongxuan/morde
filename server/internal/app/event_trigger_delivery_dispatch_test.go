package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"strings"
	"testing"
	"time"

	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"
	"morde/server/internal/domain/eventtrigger"
	"morde/server/internal/domain/task"
)

func TestEventTriggerDeliveryDispatcherRecordsExactWaitWithStableReceipt(t *testing.T) {
	payload := []byte(`{"event_type":"build.completed","task_id":"q1234567","task_revision":4,"wait_sequence":2}`)
	triggers := &deliveryDispatchTriggerReaderStub{record: dispatchTriggerRecord()}
	authorizer := &deliveryDispatchAuthorizerStub{taskAuthorizationVersion: 9}
	waitStore := &deliveryDispatchWaitStoreStub{}
	dispatcher := newTestEventTriggerDeliveryDispatcher(t, triggers, authorizer, waitStore)
	record := dispatchableEventTriggerDelivery(payload)
	if err := dispatcher.Dispatch(context.Background(), record, payload); err != nil {
		t.Fatal(err)
	}
	if triggers.ownerID != record.Delivery.OwnerID || triggers.triggerID != string(record.Delivery.TriggerID) {
		t.Fatalf("trigger lookup scope = owner %q, trigger %q", triggers.ownerID, triggers.triggerID)
	}
	if len(authorizer.requests) != 1 || len(waitStore.events) != 1 {
		t.Fatalf("authorizer/store calls = %d/%d", len(authorizer.requests), len(waitStore.events))
	}
	request := authorizer.requests[0]
	event := waitStore.events[0]
	if request.TaskID != "q1234567" || request.OwnerID != "u1234567" || request.TaskRevision != 4 || request.WaitSequence != 2 ||
		request.EventID != "o1234567" || request.EventType != "external_event" ||
		request.SourceKind != task.TaskWaitEventSourceWebhook || request.SourceID != "e1234567" || request.SourceAuthorizationVersion != 3 {
		t.Fatalf("Task wait ingress request = %#v", request)
	}
	if event.EventID != request.EventID || event.TaskAuthorizationVersion != 9 {
		t.Fatalf("recorded Task wait event = %#v", event)
	}
}

func TestGitHubRepositoryDispatchUsesStrictClientPayloadAndConfiguredWaitEvent(t *testing.T) {
	payload := []byte(`{"action":"finish-build","client_payload":{"task_id":"q1234567","task_revision":4,"wait_sequence":2}}`)
	trigger := dispatchTriggerRecord()
	trigger.Config.Protocol = eventtrigger.EventTriggerProtocolGitHub
	trigger.Config.EventTypes = []string{"repository_dispatch"}
	triggers := &deliveryDispatchTriggerReaderStub{record: trigger}
	authorizer := &deliveryDispatchAuthorizerStub{taskAuthorizationVersion: 9}
	waitStore := &deliveryDispatchWaitStoreStub{}
	dispatcher := newTestEventTriggerDeliveryDispatcher(t, triggers, authorizer, waitStore)
	record := dispatchableEventTriggerDelivery(payload)
	record.Delivery.Protocol = eventtrigger.WebhookProtocolGitHub
	record.Delivery.EventType = "repository_dispatch"
	if err := dispatcher.Dispatch(context.Background(), record, payload); err != nil {
		t.Fatal(err)
	}
	if len(authorizer.requests) != 1 || len(waitStore.events) != 1 {
		t.Fatalf("GitHub ingress calls = %d/%d", len(authorizer.requests), len(waitStore.events))
	}
	request := authorizer.requests[0]
	if request.TaskID != "q1234567" || request.TaskRevision != 4 || request.WaitSequence != 2 || request.EventID != record.Delivery.ReceiptID || request.EventType != "external_event" {
		t.Fatalf("GitHub repository_dispatch wait target = %#v", request)
	}
}

func TestGitHubDeliveryFailsClosedOutsideRepositoryDispatchOrWithAmbiguousClientPayload(t *testing.T) {
	t.Run("event not subscribed", func(t *testing.T) {
		payload := []byte(`{"action":"opened","client_payload":{"task_id":"q1234567","task_revision":4,"wait_sequence":2}}`)
		trigger := dispatchTriggerRecord()
		trigger.Config.Protocol = eventtrigger.EventTriggerProtocolGitHub
		trigger.Config.EventTypes = []string{"repository_dispatch"}
		triggers := &deliveryDispatchTriggerReaderStub{record: trigger}
		waitStore := &deliveryDispatchWaitStoreStub{}
		dispatcher := newTestEventTriggerDeliveryDispatcher(t, triggers, &deliveryDispatchAuthorizerStub{}, waitStore)
		record := dispatchableEventTriggerDelivery(payload)
		record.Delivery.Protocol = eventtrigger.WebhookProtocolGitHub
		record.Delivery.EventType = "issues"
		if err := dispatcher.Dispatch(context.Background(), record, payload); dispatchErrorCode(err) != "trigger_changed" {
			t.Fatalf("unsubscribed GitHub event error = %v, code %q", err, dispatchErrorCode(err))
		}
		if len(waitStore.events) != 0 {
			t.Fatal("unsupported GitHub event reached Task wait ingress")
		}
	})

	t.Run("missing exact wait field", func(t *testing.T) {
		payload := []byte(`{"action":"finish-build","client_payload":{"task_id":"q1234567","task_revision":4}}`)
		trigger := dispatchTriggerRecord()
		trigger.Config.Protocol = eventtrigger.EventTriggerProtocolGitHub
		trigger.Config.EventTypes = []string{"repository_dispatch"}
		triggers := &deliveryDispatchTriggerReaderStub{record: trigger}
		waitStore := &deliveryDispatchWaitStoreStub{}
		dispatcher := newTestEventTriggerDeliveryDispatcher(t, triggers, &deliveryDispatchAuthorizerStub{}, waitStore)
		record := dispatchableEventTriggerDelivery(payload)
		record.Delivery.Protocol = eventtrigger.WebhookProtocolGitHub
		record.Delivery.EventType = "repository_dispatch"
		if err := dispatcher.Dispatch(context.Background(), record, payload); dispatchErrorCode(err) != "payload_invalid" {
			t.Fatalf("missing wait_sequence error = %v, code %q", err, dispatchErrorCode(err))
		}
		if len(waitStore.events) != 0 {
			t.Fatal("incomplete GitHub client_payload reached Task wait ingress")
		}
	})

	for _, action := range []eventtrigger.Action{eventtrigger.ActionCreateTask, eventtrigger.ActionPostOnly} {
		t.Run("unsupported action "+string(action), func(t *testing.T) {
			payload := []byte(`{"action":"finish-build","client_payload":{"task_id":"q1234567","task_revision":4,"wait_sequence":2}}`)
			trigger := dispatchTriggerRecord()
			trigger.Config.Protocol = eventtrigger.EventTriggerProtocolGitHub
			trigger.Config.EventTypes = []string{"repository_dispatch"}
			trigger.Config.Action = action
			triggers := &deliveryDispatchTriggerReaderStub{record: trigger}
			waitStore := &deliveryDispatchWaitStoreStub{}
			dispatcher := newTestEventTriggerDeliveryDispatcher(t, triggers, &deliveryDispatchAuthorizerStub{}, waitStore)
			record := dispatchableEventTriggerDelivery(payload)
			record.Delivery.Protocol = eventtrigger.WebhookProtocolGitHub
			record.Delivery.EventType = "repository_dispatch"
			if err := dispatcher.Dispatch(context.Background(), record, payload); dispatchErrorCode(err) != "action_not_supported" {
				t.Fatalf("unsupported action error = %v, code %q", err, dispatchErrorCode(err))
			}
			if len(waitStore.events) != 0 {
				t.Fatal("unsupported GitHub action reached Task wait ingress")
			}
		})
	}

	t.Run("duplicate client payload key", func(t *testing.T) {
		payload := []byte(`{"action":"finish-build","client_payload":{"task_id":"q1234567","task_id":"q7654321","task_revision":4,"wait_sequence":2}}`)
		if _, err := parseGitHubRepositoryDispatchWaitTarget(payload, "repository_dispatch"); err == nil {
			t.Fatal("ambiguous GitHub client_payload was accepted")
		}
	})
}

func TestEventTriggerDeliveryDispatcherFailsStaleConfigurationAndUnsupportedActions(t *testing.T) {
	payload := []byte(`{"event_type":"build.completed","task_id":"q1234567","task_revision":4,"wait_sequence":2}`)
	cases := []struct {
		name   string
		mutate func(*eventtrigger.Trigger)
		code   string
	}{
		{name: "changed revision", mutate: func(trigger *eventtrigger.Trigger) { trigger.Revision++ }, code: "trigger_changed"},
		{name: "rotated secret", mutate: func(trigger *eventtrigger.Trigger) { trigger.SecretVersion++ }, code: "trigger_changed"},
		{name: "changed protocol", mutate: func(trigger *eventtrigger.Trigger) {
			trigger.Protocol = eventtrigger.EventTriggerProtocolGitHub
			trigger.EventTypes = []string{"repository_dispatch"}
		}, code: "trigger_changed"},
		{name: "disabled", mutate: func(trigger *eventtrigger.Trigger) { trigger.Enabled = false }, code: "trigger_changed"},
		{name: "no active secret", mutate: func(trigger *eventtrigger.Trigger) { trigger.HasSecret = false }, code: "trigger_changed"},
		{name: "unsupported create task", mutate: func(trigger *eventtrigger.Trigger) { trigger.Action = eventtrigger.ActionCreateTask }, code: "action_not_supported"},
		{name: "unsupported post only", mutate: func(trigger *eventtrigger.Trigger) { trigger.Action = eventtrigger.ActionPostOnly }, code: "action_not_supported"},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			trigger := dispatchTriggerRecord()
			test.mutate(&trigger.Config)
			triggers := &deliveryDispatchTriggerReaderStub{record: trigger}
			authorizer := &deliveryDispatchAuthorizerStub{taskAuthorizationVersion: 9}
			waitStore := &deliveryDispatchWaitStoreStub{}
			dispatcher := newTestEventTriggerDeliveryDispatcher(t, triggers, authorizer, waitStore)
			err := dispatcher.Dispatch(context.Background(), dispatchableEventTriggerDelivery(payload), payload)
			if dispatchErrorCode(err) != test.code {
				t.Fatalf("Dispatch() error = %v, code %q; want %q", err, dispatchErrorCode(err), test.code)
			}
			if len(waitStore.events) != 0 {
				t.Fatal("unsupported or stale trigger reached Task wait ingress")
			}
		})
	}
}

func TestEventTriggerDeliveryDispatcherRejectsAmbiguousOrMismatchedSignedPayload(t *testing.T) {
	cases := []struct {
		name    string
		payload string
		event   string
	}{
		{
			name:    "duplicate task id",
			payload: `{"event_type":"build.completed","task_id":"q1234567","task_id":"q7654321","task_revision":4,"wait_sequence":2}`,
			event:   "build.completed",
		},
		{
			name:    "nested duplicate key",
			payload: `{"event_type":"build.completed","task_id":"q1234567","task_revision":4,"wait_sequence":2,"extra":{"x":1,"x":2}}`,
			event:   "build.completed",
		},
		{
			name:    "fractional revision",
			payload: `{"event_type":"build.completed","task_id":"q1234567","task_revision":4.0,"wait_sequence":2}`,
			event:   "build.completed",
		},
		{
			name:    "persisted event mismatch",
			payload: `{"event_type":"pull_request.opened","task_id":"q1234567","task_revision":4,"wait_sequence":2}`,
			event:   "build.completed",
		},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			triggers := &deliveryDispatchTriggerReaderStub{record: dispatchTriggerRecord()}
			authorizer := &deliveryDispatchAuthorizerStub{taskAuthorizationVersion: 9}
			waitStore := &deliveryDispatchWaitStoreStub{}
			dispatcher := newTestEventTriggerDeliveryDispatcher(t, triggers, authorizer, waitStore)
			payload := []byte(test.payload)
			record := dispatchableEventTriggerDelivery(payload)
			record.Delivery.EventType = test.event
			err := dispatcher.Dispatch(context.Background(), record, payload)
			wantCode := "payload_invalid"
			if test.name == "persisted event mismatch" {
				wantCode = "event_type_mismatch"
			}
			if dispatchErrorCode(err) != wantCode {
				t.Fatalf("Dispatch() error = %v, code %q; want %q", err, dispatchErrorCode(err), wantCode)
			}
			if len(waitStore.events) != 0 {
				t.Fatal("invalid webhook payload reached Task wait ingress")
			}
		})
	}
}

func TestEventTriggerDeliveryDispatcherMakesStaleWaitVisible(t *testing.T) {
	payload := []byte(`{"event_type":"build.completed","task_id":"q1234567","task_revision":4,"wait_sequence":2}`)
	triggers := &deliveryDispatchTriggerReaderStub{record: dispatchTriggerRecord()}
	authorizer := &deliveryDispatchAuthorizerStub{err: domain.NewError(domain.CodeConflict, "wait generation changed")}
	dispatcher := newTestEventTriggerDeliveryDispatcher(t, triggers, authorizer, &deliveryDispatchWaitStoreStub{})
	err := dispatcher.Dispatch(context.Background(), dispatchableEventTriggerDelivery(payload), payload)
	if dispatchErrorCode(err) != "wait_not_current" {
		t.Fatalf("stale Task wait error = %v, code %q", err, dispatchErrorCode(err))
	}
}

func TestEventTriggerDeliveryDispatcherReconcilesOnlyExactPersistedTaskSource(t *testing.T) {
	payload := []byte(`{"event_type":"build.completed","build_id":"build-19"}`)
	record := dispatchableEventTriggerDelivery(payload)
	triggerReader := &deliveryDispatchTriggerReaderStub{record: dispatchTriggerRecord()}
	sourceReader := &deliveryDispatchTaskSourceReaderStub{
		deliveryDispatchTriggerReaderStub: triggerReader,
		found:                             true,
		source: TaskSubmissionSource{
			OwnerID: record.Delivery.OwnerID, Kind: EventTriggerTaskSubmissionSource,
			SourceID: string(record.Delivery.TriggerID), ReceiptID: record.Delivery.ReceiptID,
			SourceRevision: record.Delivery.TriggerRevision, SecretVersion: record.Delivery.SecretVersion,
			Protocol: record.Delivery.Protocol, EventType: record.Delivery.EventType,
			PayloadSHA256:        append([]byte(nil), record.Delivery.PayloadSHA256...),
			TargetConversationID: "c1234567", TargetModelID: "model-test",
		},
		submission: TaskSubmissionResult{
			Task:    task.Task{ID: "q1234567", OwnerID: record.Delivery.OwnerID, ConversationID: "c1234567", ModelID: "model-test"},
			Message: conversation.Message{ID: "m1234567", OwnerID: record.Delivery.OwnerID, ConversationID: "c1234567", TaskID: "q1234567"},
		},
	}
	dispatcher := newTestEventTriggerDeliveryDispatcher(t, sourceReader, &deliveryDispatchAuthorizerStub{}, &deliveryDispatchWaitStoreStub{})
	if err := dispatcher.Dispatch(context.Background(), record, payload); err != nil {
		t.Fatal(err)
	}
	if sourceReader.ownerID != record.Delivery.OwnerID || sourceReader.sourceID != string(record.Delivery.TriggerID) ||
		sourceReader.receiptID != record.Delivery.ReceiptID || triggerReader.triggerID != "" {
		t.Fatalf("source reconciliation identity=%q/%q/%q; current-trigger read=%q", sourceReader.ownerID,
			sourceReader.sourceID, sourceReader.receiptID, triggerReader.triggerID)
	}

	sourceReader.source.PayloadSHA256 = []byte("wrong")
	if err := dispatcher.Dispatch(context.Background(), record, payload); dispatchErrorCode(err) != "source_identity_conflict" {
		t.Fatalf("mismatched persisted source error = %v, code %q", err, dispatchErrorCode(err))
	}

	sourceReader.found = false
	triggerReader.record.Config.Action = eventtrigger.ActionCreateTask
	if err := dispatcher.Dispatch(context.Background(), record, payload); dispatchErrorCode(err) != "action_not_supported" {
		t.Fatalf("create_task without source record error = %v, code %q", err, dispatchErrorCode(err))
	}
}

func TestEventTriggerDeliveryDispatcherRejectsPayloadHashAndDuplicateJSON(t *testing.T) {
	validPayload := []byte(`{"event_type":"build.completed","task_id":"q1234567","task_revision":4,"wait_sequence":2}`)
	triggers := &deliveryDispatchTriggerReaderStub{record: dispatchTriggerRecord()}
	dispatcher := newTestEventTriggerDeliveryDispatcher(t, triggers, &deliveryDispatchAuthorizerStub{}, &deliveryDispatchWaitStoreStub{})
	record := dispatchableEventTriggerDelivery(validPayload)
	if err := dispatcher.Dispatch(context.Background(), record, append(validPayload, ' ')); dispatchErrorCode(err) != "payload_invalid" {
		t.Fatalf("payload hash mismatch = %v, code %q", err, dispatchErrorCode(err))
	}
	if _, err := parseEventTriggerWaitTarget([]byte(`{"x":1} {"y":2}`)); err == nil {
		t.Fatal("trailing JSON value was accepted")
	}
	if _, err := parseEventTriggerWaitTarget([]byte(`{"event_type":"build.completed","task_id":"q1234567","task_revision":4,"wait_sequence":0}`)); err == nil {
		t.Fatal("zero wait sequence was accepted")
	}
}

func TestEventTriggerDeliveryDispatcherSubmitsCreateTaskWithStableReceipt(t *testing.T) {
	payload := []byte(`{"event_type":"build.completed","summary":"deploy finished"}`)
	trigger := dispatchTriggerRecord()
	trigger.Config.Action = eventtrigger.ActionCreateTask
	triggers := &deliveryDispatchTriggerReaderStub{record: trigger}
	dispatcher := newTestEventTriggerDeliveryDispatcher(t, triggers, &deliveryDispatchAuthorizerStub{}, &deliveryDispatchWaitStoreStub{})
	submitter := &deliveryDispatchTaskSubmitterStub{}
	if err := dispatcher.SetTaskSubmitter(submitter); err != nil {
		t.Fatal(err)
	}
	record := dispatchableEventTriggerDelivery(payload)
	if err := dispatcher.Dispatch(context.Background(), record, payload); err != nil {
		t.Fatal(err)
	}
	if submitter.calls != 1 || submitter.trigger.ID != record.Delivery.TriggerID || submitter.delivery.ReceiptID != record.Delivery.ReceiptID ||
		!bytes.Equal(submitter.payload, payload) {
		t.Fatalf("Task submitter call = %#v", submitter)
	}
}

func TestEventTriggerDeliveryDispatcherTreatsUnsupportedTaskRuntimeAsPermanent(t *testing.T) {
	payload := []byte(`{"event_type":"build.completed","summary":"deploy finished"}`)
	trigger := dispatchTriggerRecord()
	trigger.Config.Action = eventtrigger.ActionCreateTask
	triggers := &deliveryDispatchTriggerReaderStub{record: trigger}
	dispatcher := newTestEventTriggerDeliveryDispatcher(t, triggers, &deliveryDispatchAuthorizerStub{}, &deliveryDispatchWaitStoreStub{})
	if err := dispatcher.SetTaskSubmitter(&deliveryDispatchTaskSubmitterStub{
		err: domain.NewError(domain.CodeUnsupported, "task runtime is unavailable"),
	}); err != nil {
		t.Fatal(err)
	}
	if err := dispatcher.Dispatch(context.Background(), dispatchableEventTriggerDelivery(payload), payload); dispatchErrorCode(err) != "action_not_supported" {
		t.Fatalf("unsupported Task runtime error = %v, code %q", err, dispatchErrorCode(err))
	}
}

func TestEventTriggerDeliveryDispatcherPostsOnlyOnceWithoutTask(t *testing.T) {
	payload := []byte(`{"event_type":"build.completed","summary":"deploy finished"}`)
	trigger := dispatchTriggerRecord()
	trigger.Config.Action = eventtrigger.ActionPostOnly
	triggers := &deliveryDispatchTriggerReaderStub{record: trigger}
	dispatcher := newTestEventTriggerDeliveryDispatcher(t, triggers, &deliveryDispatchAuthorizerStub{}, &deliveryDispatchWaitStoreStub{})
	writer := &deliveryDispatchPostOnlyWriterStub{}
	if err := dispatcher.SetPostOnlyWriter(writer); err != nil {
		t.Fatal(err)
	}
	record := dispatchableEventTriggerDelivery(payload)
	if err := dispatcher.Dispatch(context.Background(), record, payload); err != nil {
		t.Fatal(err)
	}
	if writer.calls != 1 || !strings.Contains(writer.content, "仅记录，不启动任务") || !strings.Contains(writer.content, "deploy finished") ||
		!strings.Contains(writer.content, "untrusted_event_payload") || writer.delivery.ReceiptID != record.Delivery.ReceiptID {
		t.Fatalf("post_only writer call = %#v", writer)
	}
	replay := record
	replay.ResultMessageID = "m1234567"
	triggers.triggerID = ""
	if err := dispatcher.Dispatch(context.Background(), replay, []byte("payload is not needed for receipt reconciliation")); err != nil {
		t.Fatalf("post_only replay error = %v", err)
	}
	if writer.calls != 1 || triggers.triggerID != "" {
		t.Fatalf("post_only replay repeated a side effect or reloaded trigger: calls=%d trigger=%q", writer.calls, triggers.triggerID)
	}
}

func newTestEventTriggerDeliveryDispatcher(t *testing.T, triggers EventTriggerDeliveryTriggerReader,
	authorizer TaskWaitEventIngressAuthorizer, waitStore TaskWaitEventIngressStore) *EventTriggerDeliveryDispatcher {
	t.Helper()
	ingress, err := NewTaskWaitEventIngress(authorizer, waitStore)
	if err != nil {
		t.Fatal(err)
	}
	dispatcher, err := NewEventTriggerDeliveryDispatcher(triggers, ingress)
	if err != nil {
		t.Fatal(err)
	}
	dispatcher.now = func() time.Time { return time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC) }
	return dispatcher
}

func dispatchTriggerRecord() EventTriggerRecord {
	return EventTriggerRecord{Config: eventtrigger.Trigger{
		ID: "e1234567", OwnerID: "u1234567", Name: "Build trigger", TargetConversationID: "c1234567",
		Protocol:   eventtrigger.EventTriggerProtocolGeneric,
		EventTypes: []string{"build.completed"}, Action: eventtrigger.ActionWakeWait, ActionEventType: "external_event",
		Instruction: "Continue the waiting Task", Enabled: true, Revision: 3, SecretVersion: 2, HasSecret: true,
	}}
}

func dispatchableEventTriggerDelivery(payload []byte) EventTriggerDeliveryRecord {
	digest := sha256.Sum256(payload)
	leaseUntil := time.Now().UTC().Add(time.Minute)
	payloadExpiresAt := time.Now().UTC().Add(24 * time.Hour)
	return EventTriggerDeliveryRecord{Delivery: eventtrigger.Delivery{
		ReceiptID: "o1234567", OwnerID: "u1234567", TriggerID: "e1234567", ExternalDeliveryID: "delivery-1",
		Protocol:      eventtrigger.WebhookProtocolGeneric,
		PayloadSHA256: digest[:], TriggerRevision: 3, SecretVersion: 2, EventType: "build.completed",
		Status: eventtrigger.DeliveryProcessing, Attempts: 1, LeaseOwner: "worker-a", LeaseVersion: 1,
		LeaseUntil: &leaseUntil, AvailableAt: time.Now().UTC(), PayloadExpiresAt: &payloadExpiresAt,
	}}
}

func dispatchErrorCode(err error) string {
	var dispatchErr *EventTriggerDeliveryDispatchError
	if errors.As(err, &dispatchErr) {
		return dispatchErr.Code
	}
	return ""
}

type deliveryDispatchTriggerReaderStub struct {
	record    EventTriggerRecord
	ownerID   string
	triggerID string
	err       error
}

type deliveryDispatchTaskSubmitterStub struct {
	calls    int
	trigger  eventtrigger.Trigger
	delivery eventtrigger.Delivery
	payload  []byte
	err      error
}

func (stub *deliveryDispatchTaskSubmitterStub) SubmitEventTriggerTask(_ context.Context, trigger eventtrigger.Trigger,
	delivery eventtrigger.Delivery, payload []byte) (TaskSubmissionResult, error) {
	stub.calls++
	stub.trigger, stub.delivery, stub.payload = trigger, delivery, append([]byte(nil), payload...)
	return TaskSubmissionResult{}, stub.err
}

type deliveryDispatchPostOnlyWriterStub struct {
	calls    int
	delivery eventtrigger.Delivery
	content  string
}

func (stub *deliveryDispatchPostOnlyWriterStub) PostOnly(_ context.Context, _ eventtrigger.Trigger,
	delivery eventtrigger.Delivery, content string) error {
	stub.calls++
	stub.delivery, stub.content = delivery, content
	return nil
}

type deliveryDispatchTaskSourceReaderStub struct {
	*deliveryDispatchTriggerReaderStub
	source     TaskSubmissionSource
	submission TaskSubmissionResult
	found      bool
	sourceID   string
	receiptID  string
}

func (stub *deliveryDispatchTaskSourceReaderStub) GetTaskSubmissionSource(_ context.Context, ownerID, sourceID, receiptID string) (
	TaskSubmissionSource, TaskSubmissionResult, bool, error) {
	stub.ownerID = ownerID
	stub.sourceID = sourceID
	stub.receiptID = receiptID
	return stub.source, stub.submission, stub.found, nil
}

func (stub *deliveryDispatchTriggerReaderStub) GetEventTrigger(_ context.Context, ownerID, triggerID string) (EventTriggerRecord, error) {
	stub.ownerID = ownerID
	stub.triggerID = triggerID
	if stub.err != nil {
		return EventTriggerRecord{}, stub.err
	}
	return stub.record, nil
}

type deliveryDispatchAuthorizerStub struct {
	taskAuthorizationVersion int64
	requests                 []TaskWaitEventIngressRequest
	err                      error
}

func (stub *deliveryDispatchAuthorizerStub) AuthorizeTaskWaitEvent(_ context.Context, request TaskWaitEventIngressRequest) (int64, error) {
	stub.requests = append(stub.requests, request)
	if stub.err != nil {
		return 0, stub.err
	}
	return stub.taskAuthorizationVersion, nil
}

type deliveryDispatchWaitStoreStub struct {
	events []task.TaskWaitEvent
	err    error
}

func (stub *deliveryDispatchWaitStoreStub) RecordTaskWaitEvent(_ context.Context, event task.TaskWaitEvent) (bool, error) {
	stub.events = append(stub.events, event)
	return true, stub.err
}
