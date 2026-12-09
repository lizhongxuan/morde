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

type EventTriggerDeliveryTaskSubmitter interface {
	SubmitEventTriggerTask(context.Context, eventtrigger.Trigger, eventtrigger.Delivery, []byte) (TaskSubmissionResult, error)
}

// EventTriggerStepWaitDispatcher resolves Step targets from durable server
// bindings. Webhook payload fields are never used to select a Step.
type EventTriggerStepWaitDispatcher interface {
	DispatchEventTriggerStepWaits(context.Context, eventtrigger.Delivery) (bool, error)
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
	tasks    EventTriggerDeliveryTaskSubmitter
	postOnly EventTriggerDeliveryPostOnlyWriter
	now      func() time.Time
}

func NewEventTriggerDeliveryDispatcher(triggers EventTriggerDeliveryTriggerReader, ingress *TaskWaitEventIngress) (*EventTriggerDeliveryDispatcher, error) {
	if triggers == nil || ingress == nil {
		return nil, domain.NewError(domain.CodeInvalidArgument, "event trigger delivery dispatcher dependencies are required")
	}
	return &EventTriggerDeliveryDispatcher{triggers: triggers, ingress: ingress, now: time.Now}, nil
}

func (dispatcher *EventTriggerDeliveryDispatcher) SetTaskSubmitter(submitter EventTriggerDeliveryTaskSubmitter) error {
	if dispatcher == nil || submitter == nil {
		return domain.NewError(domain.CodeInvalidArgument, "event trigger Task submitter is required")
	}
	dispatcher.tasks = submitter
	return nil
}

func (dispatcher *EventTriggerDeliveryDispatcher) SetPostOnlyWriter(writer EventTriggerDeliveryPostOnlyWriter) error {
	if dispatcher == nil || writer == nil {
		return domain.NewError(domain.CodeInvalidArgument, "event trigger post_only writer is required")
	}
	dispatcher.postOnly = writer
	return nil
}

// Dispatch reconciles an already committed Task source receipt or rechecks the
// trigger before admitting an exact Task wait target from the signed body.
func (dispatcher *EventTriggerDeliveryDispatcher) Dispatch(ctx context.Context, record EventTriggerDeliveryRecord, payload []byte) error {
	if dispatcher == nil || dispatcher.triggers == nil || dispatcher.ingress == nil {
		return domain.NewError(domain.CodeUnsupported, "event trigger delivery dispatcher is unavailable")
	}
	delivery := record.Delivery
	if err := delivery.Validate(); err != nil || delivery.Status != eventtrigger.DeliveryProcessing {
		return deliveryDispatchFailure("payload_invalid", domain.NewError(domain.CodeInvalidState, "claimed webhook delivery is invalid"))
	}
	if record.ResultMessageID != "" {
		if !domain.ValidMessageID(record.ResultMessageID) {
			return deliveryDispatchFailure("source_identity_conflict", domain.NewError(domain.CodeInvalidState, "stored post_only message identity is invalid"))
		}
		return nil
	}
	if sourceReader, ok := dispatcher.triggers.(TaskSubmissionSourceReader); ok {
		source, submission, found, err := sourceReader.GetTaskSubmissionSource(ctx, delivery.OwnerID,
			string(delivery.TriggerID), delivery.ReceiptID)
		if err != nil {
			return fmt.Errorf("reconcile webhook Task source receipt: %w", err)
		}
		if found {
			if source.OwnerID != delivery.OwnerID || source.Kind != EventTriggerTaskSubmissionSource ||
				source.SourceID != string(delivery.TriggerID) || source.ReceiptID != delivery.ReceiptID ||
				source.SourceRevision != delivery.TriggerRevision || source.SecretVersion != delivery.SecretVersion ||
				source.Protocol != delivery.Protocol || source.EventType != delivery.EventType ||
				len(source.PayloadSHA256) != sha256.Size || subtle.ConstantTimeCompare(source.PayloadSHA256, delivery.PayloadSHA256) != 1 ||
				submission.Task.ID == "" || submission.Task.OwnerID != delivery.OwnerID ||
				submission.Task.ConversationID != source.TargetConversationID || submission.Task.HostID != source.TargetHostID ||
				submission.Task.ModelID != source.TargetModelID || submission.Message.ID == "" ||
				submission.Message.TaskID != submission.Task.ID || submission.Message.OwnerID != delivery.OwnerID ||
				submission.Message.ConversationID != submission.Task.ConversationID {
				return deliveryDispatchFailure("source_identity_conflict", domain.NewError(domain.CodeConflict, "stored Task source does not match this webhook receipt"))
			}
			// A persisted source mapping proves this exact Task was accepted. It is
			// safe to report the existing outcome without re-running its side effect.
			return nil
		}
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
	if trigger.Action == eventtrigger.ActionCreateTask {
		if dispatcher.tasks == nil {
			return deliveryDispatchFailure("action_not_supported", domain.NewError(domain.CodeUnsupported, "webhook create_task is not configured"))
		}
		if _, err := dispatcher.tasks.SubmitEventTriggerTask(ctx, trigger, delivery, payload); err != nil {
			return eventTriggerTaskSubmissionFailure(err)
		}
		return nil
	}
	if trigger.Action == eventtrigger.ActionPostOnly {
		if dispatcher.postOnly == nil {
			return deliveryDispatchFailure("action_not_supported", domain.NewError(domain.CodeUnsupported, "webhook post_only is not configured"))
		}
		content, err := eventTriggerPostOnlyContent(trigger, delivery, payload)
		if err != nil {
			return deliveryDispatchFailure("payload_invalid", err)
		}
		if err := dispatcher.postOnly.PostOnly(ctx, trigger, delivery, content); err != nil {
			return eventTriggerTaskSubmissionFailure(err)
		}
		return nil
	}
	if trigger.Action != eventtrigger.ActionWakeWait {
		return deliveryDispatchFailure("action_not_supported", domain.NewError(domain.CodeUnsupported, "webhook trigger action is not supported by this dispatcher"))
	}
	// Validate the signed envelope before waking any Step, even if the body
	// does not contain a legacy whole-Task target.
	object, err := parseWebhookJSONObject(payload)
	if err != nil {
		return deliveryDispatchFailure("payload_invalid", err)
	}
	switch delivery.Protocol {
	case eventtrigger.WebhookProtocolGeneric:
		eventType, ok := object["event_type"].(string)
		if !ok || !eventtrigger.ValidEventType(eventType) {
			return deliveryDispatchFailure("payload_invalid", errors.New("signed webhook payload has no valid event_type"))
		}
		if eventType != delivery.EventType {
			return deliveryDispatchFailure("event_type_mismatch", domain.NewError(domain.CodeConflict, "signed webhook event type does not match its receipt"))
		}
	case eventtrigger.WebhookProtocolGitHub:
		if delivery.EventType != "repository_dispatch" {
			return deliveryDispatchFailure("github_event_unsupported", domain.NewError(domain.CodeUnsupported, "GitHub wake_wait supports repository_dispatch only"))
		}
	default:
		return deliveryDispatchFailure("protocol_unsupported", domain.NewError(domain.CodeInvalidState, "webhook protocol is unsupported"))
	}
	stepDelivered := false
	if fanout, ok := dispatcher.triggers.(EventTriggerStepWaitDispatcher); ok {
		stepDelivered, err = fanout.DispatchEventTriggerStepWaits(ctx, delivery)
		if err != nil {
			return deliveryDispatchFailure("wait_not_current", err)
		}
	}
	var parsed eventTriggerWaitTarget
	switch delivery.Protocol {
	case eventtrigger.WebhookProtocolGeneric:
		parsed, err = parseEventTriggerWaitTarget(payload)
		if err != nil {
			if stepDelivered {
				return nil
			}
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
			if stepDelivered {
				return nil
			}
			return deliveryDispatchFailure("payload_invalid", err)
		}
	default:
		return deliveryDispatchFailure("protocol_unsupported", domain.NewError(domain.CodeInvalidState, "webhook protocol is unsupported"))
	}

	accepted, err := dispatcher.ingress.Record(ctx, TaskWaitEventIngressRequest{
		TaskID: parsed.TaskID, OwnerID: delivery.OwnerID, TaskRevision: parsed.TaskRevision,
		WaitSequence: parsed.WaitSequence, EventID: delivery.ReceiptID, EventType: trigger.ActionEventType,
		SourceKind: task.TaskWaitEventSourceWebhook, SourceID: string(trigger.ID),
		SourceAuthorizationVersion: trigger.Revision,
	})
	if err == nil && (accepted || stepDelivered) {
		return nil
	}
	if err == nil {
		err = domain.NewError(domain.CodeConflict, "webhook wait event was not accepted")
	}
	if stepDelivered && (domain.CodeOf(err) == domain.CodeForbidden || domain.CodeOf(err) == domain.CodeNotFound || domain.CodeOf(err) == domain.CodeConflict) {
		// The old whole-Task target may be absent or stale while a server-bound
		// Step was already signaled. No target from this payload is promoted.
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

func eventTriggerPostOnlyContent(trigger eventtrigger.Trigger, delivery eventtrigger.Delivery, payload []byte) (string, error) {
	object, err := parseWebhookJSONObject(payload)
	if err != nil {
		return "", err
	}
	canonicalPayload, err := json.Marshal(object)
	if err != nil {
		return "", err
	}
	content := fmt.Sprintf("外部事件通知（仅记录，不启动任务）\n触发器：%s\n说明：%s\n事件类型：%s\n\n以下为外部来源数据：\n<untrusted_event_payload protocol=%q>\n%s\n</untrusted_event_payload>",
		trigger.Name, trigger.Instruction, delivery.EventType, string(delivery.Protocol), canonicalPayload)
	if len(canonicalPayload) > eventTriggerTaskPayloadMaxBytes || !validBoundedText(content, 32768) {
		return "", domain.NewError(domain.CodeRequestTooLarge, "webhook post_only content exceeds the conversation message limit")
	}
	return content, nil
}

func eventTriggerTaskSubmissionFailure(err error) error {
	var code string
	switch domain.CodeOf(err) {
	case domain.CodeInvalidArgument:
		code = "payload_invalid"
	case domain.CodeRequestTooLarge:
		code = "payload_too_large"
	case domain.CodeForbidden, domain.CodeUnauthenticated:
		code = "authorization_changed"
	case domain.CodeNotFound:
		code = "target_unavailable"
	case domain.CodeConflict, domain.CodeIdempotencyConflict:
		code = "task_submission_conflict"
	case domain.CodeQuotaExceeded, domain.CodeRateLimited:
		code = "quota_exceeded"
	case domain.CodeUnsupported:
		code = "action_not_supported"
	case domain.CodeInvalidState:
		code = "task_submission_rejected"
	default:
		return err
	}
	return deliveryDispatchFailure(code, err)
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
