package app

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestSignEventTriggerWebhookMatchesCanonicalRawBody(t *testing.T) {
	input := EventTriggerWebhookSigningInput{
		Secret:     eventTriggerSignatureTestBytesOf('k', EventTriggerWebhookMinSecretBytes),
		Timestamp:  "1760000000",
		DeliveryID: "delivery-1/part.a",
		Body:       []byte("{\"message\":\"café\"} \n"),
	}

	got, err := SignEventTriggerWebhook(input)
	if err != nil {
		t.Fatalf("SignEventTriggerWebhook() error = %v", err)
	}
	bodyDigest := sha256.Sum256(input.Body)
	canonical := fmt.Sprintf("morde-webhook-v1\n%s\n%s\n%x", input.Timestamp, input.DeliveryID, bodyDigest)
	mac := hmac.New(sha256.New, input.Secret)
	_, _ = mac.Write([]byte(canonical))
	want := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	if got != want {
		t.Fatalf("signature = %q, want %q", got, want)
	}
}

func TestVerifyEventTriggerWebhookUsesExactRawBody(t *testing.T) {
	input := validWebhookSigningInput()
	signature, err := SignEventTriggerWebhook(input)
	if err != nil {
		t.Fatalf("SignEventTriggerWebhook() error = %v", err)
	}
	now := time.Unix(2_000_000_000, 0)
	verification := EventTriggerWebhookVerificationInput{
		EventTriggerWebhookSigningInput: input,
		Signature:                       signature,
		Now:                             now,
	}
	if err := VerifyEventTriggerWebhook(verification); err != nil {
		t.Fatalf("VerifyEventTriggerWebhook() error = %v", err)
	}

	verification.Body = []byte("{\"ok\": true}")
	if err := VerifyEventTriggerWebhook(verification); !hasSignatureErrorCode(err, EventTriggerWebhookSignatureMismatch) {
		t.Fatalf("changed raw body error = %v, want signature mismatch", err)
	}
}

func TestVerifyEventTriggerWebhookRejectsMalformedSignatures(t *testing.T) {
	input := validWebhookSigningInput()
	signature, err := SignEventTriggerWebhook(input)
	if err != nil {
		t.Fatalf("SignEventTriggerWebhook() error = %v", err)
	}
	invalid := []string{
		"",
		"sha512=" + strings.TrimPrefix(signature, "sha256="),
		"sha256=" + strings.Repeat("0", sha256.Size*2-1),
		"sha256=" + strings.Repeat("g", sha256.Size*2),
		"sha256=" + strings.Repeat("A", sha256.Size*2),
		" sha256=" + strings.TrimPrefix(signature, "sha256="),
	}
	for _, value := range invalid {
		t.Run(value, func(t *testing.T) {
			verification := EventTriggerWebhookVerificationInput{
				EventTriggerWebhookSigningInput: input,
				Signature:                       value,
				Now:                             time.Unix(2_000_000_000, 0),
			}
			if err := VerifyEventTriggerWebhook(verification); !hasSignatureErrorCode(err, EventTriggerWebhookSignatureInvalidFormat) {
				t.Fatalf("VerifyEventTriggerWebhook() error = %v, want invalid format", err)
			}
		})
	}

	verification := EventTriggerWebhookVerificationInput{
		EventTriggerWebhookSigningInput: input,
		Signature:                       signature[:len(signature)-1] + "0",
		Now:                             time.Unix(2_000_000_000, 0),
	}
	if err := VerifyEventTriggerWebhook(verification); !hasSignatureErrorCode(err, EventTriggerWebhookSignatureMismatch) {
		t.Fatalf("modified signature error = %v, want mismatch", err)
	}
}

func TestVerifyEventTriggerWebhookTimestampWindowIsInclusive(t *testing.T) {
	now := time.Unix(2_000_000_000, 0)
	for _, offset := range []int64{-300, 300} {
		t.Run(fmt.Sprintf("boundary_%d", offset), func(t *testing.T) {
			input := validWebhookSigningInput()
			input.Timestamp = fmt.Sprintf("%d", now.Unix()+offset)
			signature, err := SignEventTriggerWebhook(input)
			if err != nil {
				t.Fatalf("SignEventTriggerWebhook() error = %v", err)
			}
			if err := VerifyEventTriggerWebhook(EventTriggerWebhookVerificationInput{
				EventTriggerWebhookSigningInput: input,
				Signature:                       signature,
				Now:                             now,
			}); err != nil {
				t.Fatalf("boundary timestamp rejected: %v", err)
			}
		})
	}
	for _, offset := range []int64{-301, 301} {
		t.Run(fmt.Sprintf("outside_%d", offset), func(t *testing.T) {
			input := validWebhookSigningInput()
			input.Timestamp = fmt.Sprintf("%d", now.Unix()+offset)
			signature, err := SignEventTriggerWebhook(input)
			if err != nil {
				t.Fatalf("SignEventTriggerWebhook() error = %v", err)
			}
			if err := VerifyEventTriggerWebhook(EventTriggerWebhookVerificationInput{
				EventTriggerWebhookSigningInput: input,
				Signature:                       signature,
				Now:                             now,
			}); !hasSignatureErrorCode(err, EventTriggerWebhookSignatureStaleTime) {
				t.Fatalf("outside timestamp error = %v, want out-of-window", err)
			}
		})
	}
}

func TestSignEventTriggerWebhookRejectsInvalidInputs(t *testing.T) {
	base := validWebhookSigningInput()
	tests := []struct {
		name string
		edit func(*EventTriggerWebhookSigningInput)
		want EventTriggerWebhookSignatureErrorCode
	}{
		{name: "empty secret", edit: func(value *EventTriggerWebhookSigningInput) { value.Secret = nil }, want: EventTriggerWebhookSignatureInvalidSecret},
		{name: "short secret", edit: func(value *EventTriggerWebhookSigningInput) {
			value.Secret = eventTriggerSignatureTestBytesOf('k', EventTriggerWebhookMinSecretBytes-1)
		}, want: EventTriggerWebhookSignatureInvalidSecret},
		{name: "long secret", edit: func(value *EventTriggerWebhookSigningInput) {
			value.Secret = eventTriggerSignatureTestBytesOf('k', EventTriggerWebhookMaxSecretBytes+1)
		}, want: EventTriggerWebhookSignatureInvalidSecret},
		{name: "missing timestamp", edit: func(value *EventTriggerWebhookSigningInput) { value.Timestamp = "" }, want: EventTriggerWebhookSignatureInvalidTime},
		{name: "negative timestamp", edit: func(value *EventTriggerWebhookSigningInput) { value.Timestamp = "-1" }, want: EventTriggerWebhookSignatureInvalidTime},
		{name: "timestamp sign", edit: func(value *EventTriggerWebhookSigningInput) { value.Timestamp = "+2000000000" }, want: EventTriggerWebhookSignatureInvalidTime},
		{name: "timestamp whitespace", edit: func(value *EventTriggerWebhookSigningInput) { value.Timestamp = " 2000000000" }, want: EventTriggerWebhookSignatureInvalidTime},
		{name: "timestamp leading zero", edit: func(value *EventTriggerWebhookSigningInput) { value.Timestamp = "02000000000" }, want: EventTriggerWebhookSignatureInvalidTime},
		{name: "timestamp overflow", edit: func(value *EventTriggerWebhookSigningInput) { value.Timestamp = "9223372036854775808" }, want: EventTriggerWebhookSignatureInvalidTime},
		{name: "empty delivery ID", edit: func(value *EventTriggerWebhookSigningInput) { value.DeliveryID = "" }, want: EventTriggerWebhookSignatureInvalidID},
		{name: "invalid first byte", edit: func(value *EventTriggerWebhookSigningInput) { value.DeliveryID = "-delivery" }, want: EventTriggerWebhookSignatureInvalidID},
		{name: "newline delivery ID", edit: func(value *EventTriggerWebhookSigningInput) { value.DeliveryID = "delivery\nid" }, want: EventTriggerWebhookSignatureInvalidID},
		{name: "unicode delivery ID", edit: func(value *EventTriggerWebhookSigningInput) { value.DeliveryID = "投递-1" }, want: EventTriggerWebhookSignatureInvalidID},
		{name: "long delivery ID", edit: func(value *EventTriggerWebhookSigningInput) {
			value.DeliveryID = strings.Repeat("a", EventTriggerWebhookMaxDeliveryIDBytes+1)
		}, want: EventTriggerWebhookSignatureInvalidID},
		{name: "body too large", edit: func(value *EventTriggerWebhookSigningInput) {
			value.Body = eventTriggerSignatureTestBytesOf('x', EventTriggerWebhookMaxBodyBytes+1)
		}, want: EventTriggerWebhookSignatureBodyTooLarge},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			input := base
			input.Secret = append([]byte(nil), base.Secret...)
			input.Body = append([]byte(nil), base.Body...)
			test.edit(&input)
			if _, err := SignEventTriggerWebhook(input); !hasSignatureErrorCode(err, test.want) {
				t.Fatalf("SignEventTriggerWebhook() error = %v, want code %q", err, test.want)
			}
		})
	}
}

func TestEventTriggerWebhookPayloadLimitIncludesBoundary(t *testing.T) {
	input := validWebhookSigningInput()
	input.Body = eventTriggerSignatureTestBytesOf('x', EventTriggerWebhookMaxBodyBytes)
	if _, err := SignEventTriggerWebhook(input); err != nil {
		t.Fatalf("body at maximum size rejected: %v", err)
	}
	input.Body = append(input.Body, 'x')
	if err := VerifyEventTriggerWebhook(EventTriggerWebhookVerificationInput{
		EventTriggerWebhookSigningInput: input,
		Signature:                       "sha256=" + strings.Repeat("0", sha256.Size*2),
		Now:                             time.Unix(2_000_000_000, 0),
	}); !hasSignatureErrorCode(err, EventTriggerWebhookSignatureBodyTooLarge) {
		t.Fatalf("oversized verification error = %v, want body too large", err)
	}
}

func TestGitHubWebhookSignatureMatchesOfficialRawBodyVector(t *testing.T) {
	secret := []byte("It's a Secret to Everybody")
	body := []byte("Hello, World!")
	const want = "sha256=757107ea0eb2509fc211221cce984b8a37570b6d7586c22c46f4379c8b043e17"
	signature, err := SignGitHubWebhookPayload(secret, body)
	if err != nil || signature != want {
		t.Fatalf("GitHub signature = %q, %v; want %q", signature, err, want)
	}
	if err := VerifyGitHubWebhookPayload(GitHubWebhookVerificationInput{Secret: secret, Body: body, Signature: want}); err != nil {
		t.Fatalf("official GitHub signature rejected: %v", err)
	}
	if err := VerifyGitHubWebhookPayload(GitHubWebhookVerificationInput{Secret: secret, Body: []byte("Hello, World! "), Signature: want}); !hasSignatureErrorCode(err, EventTriggerWebhookSignatureMismatch) {
		t.Fatalf("modified raw body error = %v, want signature mismatch", err)
	}
	if err := VerifyGitHubWebhookPayload(GitHubWebhookVerificationInput{Secret: secret, Body: body, Signature: "sha1=" + strings.Repeat("0", 40)}); !hasSignatureErrorCode(err, EventTriggerWebhookSignatureInvalidFormat) {
		t.Fatalf("legacy SHA-1 header error = %v, want invalid format", err)
	}
}

func TestVerifyEventTriggerWebhookRejectsZeroClock(t *testing.T) {
	input := validWebhookSigningInput()
	signature, err := SignEventTriggerWebhook(input)
	if err != nil {
		t.Fatalf("SignEventTriggerWebhook() error = %v", err)
	}
	if err := VerifyEventTriggerWebhook(EventTriggerWebhookVerificationInput{
		EventTriggerWebhookSigningInput: input,
		Signature:                       signature,
	}); !hasSignatureErrorCode(err, EventTriggerWebhookSignatureInvalidInput) {
		t.Fatalf("zero-clock verification error = %v, want invalid input", err)
	}
}

func TestEventTriggerWebhookSignatureErrorsDoNotExposeInput(t *testing.T) {
	secret := "very-secret-value-that-must-not-appear"
	input := validWebhookSigningInput()
	input.Secret = []byte(secret)
	input.DeliveryID = "bad\n" + secret
	_, err := SignEventTriggerWebhook(input)
	if err == nil || strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), input.DeliveryID) {
		t.Fatalf("validation error disclosed request input: %v", err)
	}
}

func validWebhookSigningInput() EventTriggerWebhookSigningInput {
	return EventTriggerWebhookSigningInput{
		Secret:     eventTriggerSignatureTestBytesOf('s', EventTriggerWebhookMinSecretBytes),
		Timestamp:  "2000000000",
		DeliveryID: "delivery-123",
		Body:       []byte(`{"ok":true}`),
	}
}

func eventTriggerSignatureTestBytesOf(value byte, count int) []byte {
	result := make([]byte, count)
	for i := range result {
		result[i] = value
	}
	return result
}

func hasSignatureErrorCode(err error, code EventTriggerWebhookSignatureErrorCode) bool {
	var typed *EventTriggerWebhookSignatureError
	return errors.As(err, &typed) && typed.Code == code
}
