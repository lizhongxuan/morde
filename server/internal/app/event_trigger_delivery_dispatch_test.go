package app

import (
	"context"
	"crypto/sha256"
	"errors"
	"testing"
	"time"

	"morde/server/internal/domain"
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
