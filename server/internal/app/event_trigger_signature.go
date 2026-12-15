package app

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"time"
)

const (
	// EventTriggerWebhookMaxBodyBytes is the maximum raw payload accepted by a webhook.
	EventTriggerWebhookMaxBodyBytes       = 256 << 10
	EventTriggerWebhookMaxDeliveryIDBytes = 128
	EventTriggerWebhookMinSecretBytes     = 32
	EventTriggerWebhookMaxSecretBytes     = 4096
	eventTriggerWebhookSignatureVersion   = "morde-webhook-v1"
	eventTriggerWebhookSignaturePrefix    = "sha256="
	eventTriggerWebhookSignatureSkew      = 5 * time.Minute
)

type EventTriggerWebhookSignatureErrorCode string

const (
	EventTriggerWebhookSignatureInvalidInput  EventTriggerWebhookSignatureErrorCode = "invalid_input"
	EventTriggerWebhookSignatureInvalidSecret EventTriggerWebhookSignatureErrorCode = "invalid_secret"
	EventTriggerWebhookSignatureInvalidTime   EventTriggerWebhookSignatureErrorCode = "invalid_timestamp"
	EventTriggerWebhookSignatureStaleTime     EventTriggerWebhookSignatureErrorCode = "timestamp_out_of_window"
	EventTriggerWebhookSignatureInvalidID     EventTriggerWebhookSignatureErrorCode = "invalid_delivery_id"
	EventTriggerWebhookSignatureBodyTooLarge  EventTriggerWebhookSignatureErrorCode = "body_too_large"
	EventTriggerWebhookSignatureInvalidFormat EventTriggerWebhookSignatureErrorCode = "invalid_signature_format"
	EventTriggerWebhookSignatureMismatch      EventTriggerWebhookSignatureErrorCode = "signature_mismatch"
)

// EventTriggerWebhookSignatureError reports a stable failure category without
// including request headers, payloads, or secret material in its message.
type EventTriggerWebhookSignatureError struct {
	Code EventTriggerWebhookSignatureErrorCode
}

func (e *EventTriggerWebhookSignatureError) Error() string {
	if e == nil {
		return "webhook signature validation failed"
	}
	return fmt.Sprintf("webhook signature validation failed: %s", e.Code)
}

func (e *EventTriggerWebhookSignatureError) Is(target error) bool {
	other, ok := target.(*EventTriggerWebhookSignatureError)
	return ok && e != nil && other != nil && e.Code == other.Code
}

func eventTriggerWebhookSignatureError(code EventTriggerWebhookSignatureErrorCode) error {
	return &EventTriggerWebhookSignatureError{Code: code}
}

type EventTriggerWebhookSigningInput struct {
	Secret     []byte
	Timestamp  string
	DeliveryID string
	Body       []byte
}

type EventTriggerWebhookVerificationInput struct {
	EventTriggerWebhookSigningInput
	Signature string
	Now       time.Time
}

type GitHubWebhookVerificationInput struct {
	Secret    []byte
	Body      []byte
	Signature string
}

// SignEventTriggerWebhook returns the canonical sha256= HMAC header value.
// The body is hashed as received; callers must not decode and re-encode it.
func SignEventTriggerWebhook(input EventTriggerWebhookSigningInput) (string, error) {
	if err := validateEventTriggerWebhookSigningInput(input); err != nil {
		return "", err
	}
	sum := eventTriggerWebhookMAC(input)
	return eventTriggerWebhookSignaturePrefix + hex.EncodeToString(sum), nil
}

// VerifyEventTriggerWebhook authenticates the exact raw request body and
// rejects timestamps outside a five-minute window in either direction.
func VerifyEventTriggerWebhook(input EventTriggerWebhookVerificationInput) error {
	if input.Now.IsZero() {
		return eventTriggerWebhookSignatureError(EventTriggerWebhookSignatureInvalidInput)
	}
	if err := validateEventTriggerWebhookSigningInput(input.EventTriggerWebhookSigningInput); err != nil {
		return err
	}
	timestamp, err := parseCanonicalEventTriggerWebhookTimestamp(input.Timestamp)
	if err != nil {
		return err
	}
	eventTime := time.Unix(timestamp, 0)
	if eventTime.Before(input.Now.Add(-eventTriggerWebhookSignatureSkew)) ||
		eventTime.After(input.Now.Add(eventTriggerWebhookSignatureSkew)) {
		return eventTriggerWebhookSignatureError(EventTriggerWebhookSignatureStaleTime)
	}
	provided, ok := decodeEventTriggerWebhookSignature(input.Signature)
	if !ok {
		return eventTriggerWebhookSignatureError(EventTriggerWebhookSignatureInvalidFormat)
	}
	expected := eventTriggerWebhookMAC(input.EventTriggerWebhookSigningInput)
	if !hmac.Equal(expected, provided) {
		return eventTriggerWebhookSignatureError(EventTriggerWebhookSignatureMismatch)
	}
	return nil
}

// SignGitHubWebhookPayload returns GitHub's X-Hub-Signature-256 value. The
// secret and body are used exactly as supplied; GitHub signs only the raw body.
func SignGitHubWebhookPayload(secret, body []byte) (string, error) {
	if err := validateGitHubWebhookSigningInput(secret, body); err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write(body)
	return eventTriggerWebhookSignaturePrefix + hex.EncodeToString(mac.Sum(nil)), nil
}

// VerifyGitHubWebhookPayload validates X-Hub-Signature-256 against the exact
// raw body with constant-time HMAC comparison. Delivery identity is checked
// separately because GitHub does not include headers in this signature.
func VerifyGitHubWebhookPayload(input GitHubWebhookVerificationInput) error {
	if err := validateGitHubWebhookSigningInput(input.Secret, input.Body); err != nil {
		return err
	}
	provided, ok := decodeEventTriggerWebhookSignature(input.Signature)
	if !ok {
		return eventTriggerWebhookSignatureError(EventTriggerWebhookSignatureInvalidFormat)
	}
	mac := hmac.New(sha256.New, input.Secret)
	_, _ = mac.Write(input.Body)
	if !hmac.Equal(mac.Sum(nil), provided) {
		return eventTriggerWebhookSignatureError(EventTriggerWebhookSignatureMismatch)
	}
	return nil
}

func validateGitHubWebhookSigningInput(secret, body []byte) error {
	if len(secret) == 0 || len(secret) > EventTriggerWebhookMaxSecretBytes {
		return eventTriggerWebhookSignatureError(EventTriggerWebhookSignatureInvalidSecret)
	}
	if len(body) > EventTriggerWebhookMaxBodyBytes {
		return eventTriggerWebhookSignatureError(EventTriggerWebhookSignatureBodyTooLarge)
	}
	return nil
}

func validateEventTriggerWebhookSigningInput(input EventTriggerWebhookSigningInput) error {
	if len(input.Secret) < EventTriggerWebhookMinSecretBytes || len(input.Secret) > EventTriggerWebhookMaxSecretBytes {
		return eventTriggerWebhookSignatureError(EventTriggerWebhookSignatureInvalidSecret)
	}
	if _, err := parseCanonicalEventTriggerWebhookTimestamp(input.Timestamp); err != nil {
		return err
	}
	if !validEventTriggerWebhookDeliveryID(input.DeliveryID) {
		return eventTriggerWebhookSignatureError(EventTriggerWebhookSignatureInvalidID)
	}
	if len(input.Body) > EventTriggerWebhookMaxBodyBytes {
		return eventTriggerWebhookSignatureError(EventTriggerWebhookSignatureBodyTooLarge)
	}
	return nil
}

func parseCanonicalEventTriggerWebhookTimestamp(value string) (int64, error) {
	if value == "" || len(value) > 19 {
		return 0, eventTriggerWebhookSignatureError(EventTriggerWebhookSignatureInvalidTime)
	}
	for i := 0; i < len(value); i++ {
		if value[i] < '0' || value[i] > '9' {
			return 0, eventTriggerWebhookSignatureError(EventTriggerWebhookSignatureInvalidTime)
		}
	}
	if len(value) > 1 && value[0] == '0' {
		return 0, eventTriggerWebhookSignatureError(EventTriggerWebhookSignatureInvalidTime)
	}
	timestamp, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return 0, eventTriggerWebhookSignatureError(EventTriggerWebhookSignatureInvalidTime)
	}
	return timestamp, nil
}

func validEventTriggerWebhookDeliveryID(value string) bool {
	if len(value) == 0 || len(value) > EventTriggerWebhookMaxDeliveryIDBytes || !isASCIIAlphaNumeric(value[0]) {
		return false
	}
	for i := 1; i < len(value); i++ {
		c := value[i]
		if !isASCIIAlphaNumeric(c) && c != '_' && c != '.' && c != ':' && c != '/' && c != '-' {
			return false
		}
	}
	return true
}

func isASCIIAlphaNumeric(value byte) bool {
	return value >= 'a' && value <= 'z' || value >= 'A' && value <= 'Z' || value >= '0' && value <= '9'
}

func decodeEventTriggerWebhookSignature(value string) ([]byte, bool) {
	if !strings.HasPrefix(value, eventTriggerWebhookSignaturePrefix) || len(value) != len(eventTriggerWebhookSignaturePrefix)+sha256.Size*2 {
		return nil, false
	}
	encoded := value[len(eventTriggerWebhookSignaturePrefix):]
	if strings.ToLower(encoded) != encoded {
		return nil, false
	}
	decoded, err := hex.DecodeString(encoded)
	return decoded, err == nil && len(decoded) == sha256.Size
}

func eventTriggerWebhookMAC(input EventTriggerWebhookSigningInput) []byte {
	bodyDigest := sha256.Sum256(input.Body)
	canonical := eventTriggerWebhookSignatureVersion + "\n" + input.Timestamp + "\n" + input.DeliveryID + "\n" + hex.EncodeToString(bodyDigest[:])
	mac := hmac.New(sha256.New, input.Secret)
	_, _ = mac.Write([]byte(canonical))
	return mac.Sum(nil)
}
