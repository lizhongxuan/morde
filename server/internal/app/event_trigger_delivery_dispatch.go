package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"
	"unicode/utf8"

	"morde/server/internal/domain"
	"morde/server/internal/domain/eventtrigger"
	"morde/server/internal/domain/task"
)

// EventTriggerDeliveryTriggerReader performs an owner-scoped read of the live
// trigger configuration. Delivery rows alone are not authorization evidence.
type EventTriggerDeliveryTriggerReader interface {
	GetEventTrigger(context.Context, string, string) (EventTriggerRecord, error)
}

type EventTriggerDeliveryDispatchError struct {
	Code  string
	Cause error
}

func (err *EventTriggerDeliveryDispatchError) Error() string {
	if err == nil {
		return "event trigger delivery dispatch failed"
	}
	return "event trigger delivery dispatch failed: " + err.Code
}

func (err *EventTriggerDeliveryDispatchError) Unwrap() error {
	if err == nil {
		return nil
	}
	return err.Cause
}

type EventTriggerDeliveryDispatcher struct {
	triggers EventTriggerDeliveryTriggerReader
	ingress  *TaskWaitEventIngress
	now      func() time.Time
}

func NewEventTriggerDeliveryDispatcher(triggers EventTriggerDeliveryTriggerReader, ingress *TaskWaitEventIngress) (*EventTriggerDeliveryDispatcher, error) {
	if triggers == nil || ingress == nil {
		return nil, domain.NewError(domain.CodeInvalidArgument, "event trigger delivery dispatcher dependencies are required")
	}
	return &EventTriggerDeliveryDispatcher{triggers: triggers, ingress: ingress, now: time.Now}, nil
}

// Dispatch rechecks the trigger that owns a claimed receipt and admits only an
// exact Task wait target carried in the original signed webhook body.
func (dispatcher *EventTriggerDeliveryDispatcher) Dispatch(ctx context.Context, record EventTriggerDeliveryRecord, payload []byte) error {
	if dispatcher == nil || dispatcher.triggers == nil || dispatcher.ingress == nil {
		return domain.NewError(domain.CodeUnsupported, "event trigger delivery dispatcher is unavailable")
	}
	delivery := record.Delivery
	if err := delivery.Validate(); err != nil || delivery.Status != eventtrigger.DeliveryProcessing {
		return deliveryDispatchFailure("payload_invalid", domain.NewError(domain.CodeInvalidState, "claimed webhook delivery is invalid"))
	}
	digest := sha256.Sum256(payload)
	if len(delivery.PayloadSHA256) != sha256.Size || subtle.ConstantTimeCompare(digest[:], delivery.PayloadSHA256) != 1 {
		return deliveryDispatchFailure("payload_invalid", domain.NewError(domain.CodeInvalidState, "webhook delivery payload does not match its receipt"))
	}

	triggerRecord, err := dispatcher.triggers.GetEventTrigger(ctx, delivery.OwnerID, string(delivery.TriggerID))
	if err != nil {
		if domain.CodeOf(err) == domain.CodeNotFound || domain.CodeOf(err) == domain.CodeForbidden {
			return deliveryDispatchFailure("trigger_changed", err)
		}
		return fmt.Errorf("load current webhook trigger configuration: %w", err)
	}
	trigger := triggerRecord.Config
	now := dispatcher.now().UTC()
	if trigger.ID != delivery.TriggerID || trigger.OwnerID != delivery.OwnerID ||
		trigger.Revision != delivery.TriggerRevision || trigger.SecretVersion != delivery.SecretVersion ||
		string(trigger.Protocol) != string(delivery.Protocol) || !trigger.Enabled || !trigger.HasSecret || trigger.DeletedAt != nil ||
		trigger.ExpiresAt != nil && !trigger.ExpiresAt.After(now) {
		return deliveryDispatchFailure("trigger_changed", domain.NewError(domain.CodeConflict, "webhook trigger configuration changed after receipt"))
	}
	if !containsEventType(trigger.EventTypes, delivery.EventType) {
		return deliveryDispatchFailure("trigger_changed", domain.NewError(domain.CodeConflict, "webhook event is no longer enabled"))
	}
	if trigger.Action != eventtrigger.ActionWakeWait {
		return deliveryDispatchFailure("action_not_supported", domain.NewError(domain.CodeUnsupported, "webhook trigger action is not supported by this dispatcher"))
	}
	var parsed eventTriggerWaitTarget
	switch delivery.Protocol {
	case eventtrigger.WebhookProtocolGeneric:
		parsed, err = parseEventTriggerWaitTarget(payload)
		if err != nil {
			return deliveryDispatchFailure("payload_invalid", err)
		}
		if parsed.EventType != delivery.EventType {
			return deliveryDispatchFailure("event_type_mismatch", domain.NewError(domain.CodeConflict, "signed webhook event type does not match its receipt"))
		}
	case eventtrigger.WebhookProtocolGitHub:
		if delivery.EventType != "repository_dispatch" {
			return deliveryDispatchFailure("github_event_unsupported", domain.NewError(domain.CodeUnsupported, "GitHub wake_wait supports repository_dispatch only"))
		}
		parsed, err = parseGitHubRepositoryDispatchWaitTarget(payload, delivery.EventType)
		if err != nil {
			return deliveryDispatchFailure("payload_invalid", err)
		}
	default:
		return deliveryDispatchFailure("protocol_unsupported", domain.NewError(domain.CodeInvalidState, "webhook protocol is unsupported"))
	}

	_, err = dispatcher.ingress.Record(ctx, TaskWaitEventIngressRequest{
		TaskID: parsed.TaskID, OwnerID: delivery.OwnerID, TaskRevision: parsed.TaskRevision,
		WaitSequence: parsed.WaitSequence, EventID: delivery.ReceiptID, EventType: trigger.ActionEventType,
		SourceKind: task.TaskWaitEventSourceWebhook, SourceID: string(trigger.ID),
		SourceAuthorizationVersion: trigger.Revision,
	})
	if err == nil {
		return nil
	}
	switch domain.CodeOf(err) {
	case domain.CodeInvalidArgument:
		return deliveryDispatchFailure("wait_event_invalid", err)
	case domain.CodeConflict, domain.CodeForbidden, domain.CodeNotFound, domain.CodeInvalidState:
		return deliveryDispatchFailure("wait_not_current", err)
	default:
		return fmt.Errorf("record webhook Task wait event: %w", err)
	}
}

type eventTriggerWaitTarget struct {
	EventType    string
	TaskID       string
	TaskRevision int64
	WaitSequence int64
}

func parseEventTriggerWaitTarget(payload []byte) (eventTriggerWaitTarget, error) {
	object, err := parseWebhookJSONObject(payload)
	if err != nil {
		return eventTriggerWaitTarget{}, err
	}
	eventType, ok := object["event_type"].(string)
	if !ok || !eventtrigger.ValidEventType(eventType) {
		return eventTriggerWaitTarget{}, errors.New("signed webhook payload has no valid event_type")
	}
	return parseTaskWaitTarget(object, eventType)
}

func parseGitHubRepositoryDispatchWaitTarget(payload []byte, eventType string) (eventTriggerWaitTarget, error) {
	if eventType != "repository_dispatch" {
		return eventTriggerWaitTarget{}, errors.New("GitHub wake_wait supports repository_dispatch only")
	}
	object, err := parseWebhookJSONObject(payload)
	if err != nil {
		return eventTriggerWaitTarget{}, err
	}
	clientPayload, ok := object["client_payload"].(map[string]any)
	if !ok {
		return eventTriggerWaitTarget{}, errors.New("GitHub repository_dispatch has no client_payload object")
	}
	return parseTaskWaitTarget(clientPayload, eventType)
}

func parseWebhookJSONObject(payload []byte) (map[string]any, error) {
	if len(payload) == 0 || !utf8.Valid(payload) {
		return nil, errors.New("signed webhook payload is empty or invalid UTF-8")
	}
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.UseNumber()
	value, err := parseStrictJSONValue(decoder)
	if err != nil {
		return nil, fmt.Errorf("decode signed webhook payload: %w", err)
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		if err == nil {
			return nil, errors.New("signed webhook payload has trailing JSON values")
		}
		return nil, fmt.Errorf("check signed webhook payload trailer: %w", err)
	}
	object, ok := value.(map[string]any)
	if !ok {
		return nil, errors.New("signed webhook payload must be a JSON object")
	}
	return object, nil
}

func parseTaskWaitTarget(object map[string]any, eventType string) (eventTriggerWaitTarget, error) {
	if !eventtrigger.ValidEventType(eventType) {
		return eventTriggerWaitTarget{}, errors.New("webhook provider event type is invalid")
	}
	taskID, ok := object["task_id"].(string)
	if !ok || !domain.ValidTaskID(taskID) {
		return eventTriggerWaitTarget{}, errors.New("signed webhook payload has no valid task_id")
	}
	taskRevision, ok := object["task_revision"].(json.Number)
	if !ok {
		return eventTriggerWaitTarget{}, errors.New("signed webhook payload has no integer task_revision")
	}
	revision, err := taskRevision.Int64()
	if err != nil || revision < 0 {
		return eventTriggerWaitTarget{}, errors.New("signed webhook payload has an invalid task_revision")
	}
	waitSequence, ok := object["wait_sequence"].(json.Number)
	if !ok {
		return eventTriggerWaitTarget{}, errors.New("signed webhook payload has no integer wait_sequence")
	}
	sequence, err := waitSequence.Int64()
	if err != nil || sequence < 1 {
		return eventTriggerWaitTarget{}, errors.New("signed webhook payload has an invalid wait_sequence")
	}
	return eventTriggerWaitTarget{EventType: eventType, TaskID: taskID, TaskRevision: revision, WaitSequence: sequence}, nil
}

func parseStrictJSONValue(decoder *json.Decoder) (any, error) {
	token, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	delimiter, ok := token.(json.Delim)
	if !ok {
		return token, nil
	}
	switch delimiter {
	case '{':
		object := make(map[string]any)
		for decoder.More() {
			keyToken, err := decoder.Token()
			if err != nil {
				return nil, err
			}
			key, ok := keyToken.(string)
			if !ok {
				return nil, errors.New("JSON object key is not a string")
			}
			if _, exists := object[key]; exists {
				return nil, fmt.Errorf("duplicate JSON object key %q", key)
			}
			value, err := parseStrictJSONValue(decoder)
			if err != nil {
				return nil, err
			}
			object[key] = value
		}
		closing, err := decoder.Token()
		if err != nil || closing != json.Delim('}') {
			return nil, errors.New("JSON object is not closed")
		}
		return object, nil
	case '[':
		values := make([]any, 0)
		for decoder.More() {
			value, err := parseStrictJSONValue(decoder)
			if err != nil {
				return nil, err
			}
			values = append(values, value)
		}
		closing, err := decoder.Token()
		if err != nil || closing != json.Delim(']') {
			return nil, errors.New("JSON array is not closed")
		}
		return values, nil
	default:
		return nil, fmt.Errorf("unexpected JSON delimiter %q", delimiter)
	}
}

func deliveryDispatchFailure(code string, cause error) *EventTriggerDeliveryDispatchError {
	return &EventTriggerDeliveryDispatchError{Code: code, Cause: cause}
}
