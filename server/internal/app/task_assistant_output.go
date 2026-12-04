package app

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"strings"
	"unicode/utf8"

	"morde/server/internal/domain"
)

const (
	taskAssistantOutputKindResult   = "task_result"
	taskAssistantOutputKindMessage  = "assistant_message"
	taskAssistantOutputKindSnapshot = "assistant_snapshot"
	taskAssistantOutputAADPrefix    = "morde-task-assistant-output-v2\n"
	taskAssistantOutputEnvelopeV2   = "MTO2"
	taskAssistantOutputEnvelopeSize = len(taskAssistantOutputEnvelopeV2) + sha256.Size
)

// TaskAssistantOutputIdentity binds protected Task output to its durable
// owner, Task, output kind, message (when applicable), and Task revision.
type TaskAssistantOutputIdentity struct {
	Kind           string `json:"kind"`
	OwnerID        string `json:"owner_id"`
	TaskID         string `json:"task_id"`
	ConversationID string `json:"conversation_id"`
	MessageID      string `json:"message_id,omitempty"`
	TurnID         string `json:"turn_id,omitempty"`
	TaskRevision   int64  `json:"task_revision"`
}

// TaskAssistantOutputRecord contains a redacted user-facing projection,
// authenticated ciphertext of the exact source, and both content digests.
type TaskAssistantOutputRecord struct {
	Projection       string
	Ciphertext       []byte
	SHA256           []byte
	ProjectionSHA256 []byte
}

func validTaskAssistantOutputIdentity(identity TaskAssistantOutputIdentity) bool {
	if !domain.ValidUserID(identity.OwnerID) || !domain.ValidTaskID(identity.TaskID) ||
		!domain.ValidConversationID(identity.ConversationID) || identity.TaskRevision < 0 ||
		(identity.TurnID != "" && !domain.ValidStepID(identity.TurnID)) {
		return false
	}
	switch identity.Kind {
	case taskAssistantOutputKindResult:
		return identity.MessageID == ""
	case taskAssistantOutputKindMessage, taskAssistantOutputKindSnapshot:
		return domain.ValidMessageID(identity.MessageID) &&
			(identity.Kind != taskAssistantOutputKindSnapshot || identity.TurnID != "")
	default:
		return false
	}
}

func taskAssistantOutputAAD(identity TaskAssistantOutputIdentity) ([]byte, error) {
	if !validTaskAssistantOutputIdentity(identity) {
		return nil, domain.InvalidArgument("task_assistant_output", "assistant output identity is invalid")
	}
	encoded, err := json.Marshal(identity)
	if err != nil {
		return nil, domain.NewError(domain.CodeInternal, "assistant output identity could not be encoded")
	}
	return append([]byte(taskAssistantOutputAADPrefix), encoded...), nil
}

func projectTaskAssistantOutput(plaintext string) (string, error) {
	if len(plaintext) > MaxAssistantReplyBytes || !utf8.ValidString(plaintext) || strings.ContainsRune(plaintext, '\x00') {
		return "", domain.InvalidArgument("task_assistant_output", "assistant output is invalid or exceeds its size limit")
	}
	projection, _ := taskStepSanitizedText(plaintext)
	if len(projection) > MaxAssistantReplyBytes || !utf8.ValidString(projection) || strings.ContainsRune(projection, '\x00') {
		return "", domain.NewError(domain.CodeInvalidState, "assistant output redaction failed")
	}
	secondPass, _ := taskStepSanitizedText(projection)
	if secondPass != projection {
		return "", domain.NewError(domain.CodeInvalidState, "assistant output redaction was not stable")
	}
	return projection, nil
}

// SealTaskAssistantOutput protects the exact output and returns a complete,
// redacted projection for user-visible storage. Redaction runs over the full
// string before any caller splits the projection into stream chunks.
func SealTaskAssistantOutput(sealer *Sealer, identity TaskAssistantOutputIdentity, plaintext string) (TaskAssistantOutputRecord, error) {
	if sealer == nil {
		return TaskAssistantOutputRecord{}, domain.InvalidArgument("task_assistant_output", "assistant output sealer is required")
	}
	aad, err := taskAssistantOutputAAD(identity)
	if err != nil {
		return TaskAssistantOutputRecord{}, err
	}
	projection, err := projectTaskAssistantOutput(plaintext)
	if err != nil {
		return TaskAssistantOutputRecord{}, err
	}
	digest := sha256.Sum256([]byte(plaintext))
	projectionDigest := sha256.Sum256([]byte(projection))
	envelope := make([]byte, 0, taskAssistantOutputEnvelopeSize+len(plaintext))
	envelope = append(envelope, taskAssistantOutputEnvelopeV2...)
	envelope = append(envelope, projectionDigest[:]...)
	envelope = append(envelope, plaintext...)
	ciphertext, err := sealer.SealWithAAD(envelope, aad)
	if err != nil {
		return TaskAssistantOutputRecord{}, domain.NewError(domain.CodeInternal, "assistant output could not be encrypted")
	}
	return TaskAssistantOutputRecord{Projection: projection, Ciphertext: ciphertext,
		SHA256: append([]byte(nil), digest[:]...), ProjectionSHA256: append([]byte(nil), projectionDigest[:]...)}, nil
}

// OpenTaskAssistantOutput authenticates the ciphertext against its persisted
// identity and confirms the saved projection is exactly the sanitized form.
func OpenTaskAssistantOutput(sealer *Sealer, identity TaskAssistantOutputIdentity, record TaskAssistantOutputRecord) (string, error) {
	aad, err := taskAssistantOutputAAD(identity)
	if err != nil || sealer == nil || len(record.Projection) > MaxAssistantReplyBytes || !utf8.ValidString(record.Projection) ||
		strings.ContainsRune(record.Projection, '\x00') || len(record.Ciphertext) < taskAssistantOutputEnvelopeSize+28 ||
		len(record.Ciphertext) > MaxAssistantReplyBytes+taskAssistantOutputEnvelopeSize+28 ||
		len(record.SHA256) != sha256.Size || len(record.ProjectionSHA256) != sha256.Size {
		return "", domain.NewError(domain.CodeInvalidState, "stored assistant output identity is invalid")
	}
	envelope, err := sealer.OpenWithAAD(record.Ciphertext, aad)
	if err != nil || len(envelope) < taskAssistantOutputEnvelopeSize ||
		string(envelope[:len(taskAssistantOutputEnvelopeV2)]) != taskAssistantOutputEnvelopeV2 {
		return "", domain.NewError(domain.CodeInvalidState, "stored assistant output could not be opened")
	}
	projectionDigest := sha256.Sum256([]byte(record.Projection))
	if !bytes.Equal(projectionDigest[:], record.ProjectionSHA256) ||
		!bytes.Equal(envelope[len(taskAssistantOutputEnvelopeV2):taskAssistantOutputEnvelopeSize], projectionDigest[:]) {
		return "", domain.NewError(domain.CodeInvalidState, "stored assistant output projection changed")
	}
	plaintext := envelope[taskAssistantOutputEnvelopeSize:]
	if len(plaintext) > MaxAssistantReplyBytes || !utf8.Valid(plaintext) || bytes.IndexByte(plaintext, 0) >= 0 {
		return "", domain.NewError(domain.CodeInvalidState, "stored assistant output could not be opened")
	}
	digest := sha256.Sum256(plaintext)
	if !bytes.Equal(digest[:], record.SHA256) {
		return "", domain.NewError(domain.CodeInvalidState, "stored assistant output digest changed")
	}
	return string(plaintext), nil
}

// VerifyTaskAssistantOutputCiphertext authenticates the output identity and
// source digest without depending on the user-facing projection. Key bootstrap
// uses this before it can trust projected rows as evidence of the active key.
func VerifyTaskAssistantOutputCiphertext(sealer *Sealer, identity TaskAssistantOutputIdentity, ciphertext, expectedSHA256, expectedProjectionSHA256 []byte) error {
	aad, err := taskAssistantOutputAAD(identity)
	if err != nil || sealer == nil || len(ciphertext) < taskAssistantOutputEnvelopeSize+28 ||
		len(ciphertext) > MaxAssistantReplyBytes+taskAssistantOutputEnvelopeSize+28 ||
		len(expectedSHA256) != sha256.Size || len(expectedProjectionSHA256) != sha256.Size {
		return domain.NewError(domain.CodeInvalidState, "stored assistant output identity is invalid")
	}
	envelope, err := sealer.OpenWithAAD(ciphertext, aad)
	if err != nil || len(envelope) < taskAssistantOutputEnvelopeSize ||
		string(envelope[:len(taskAssistantOutputEnvelopeV2)]) != taskAssistantOutputEnvelopeV2 {
		return domain.NewError(domain.CodeInvalidState, "stored assistant output could not be opened")
	}
	if !bytes.Equal(envelope[len(taskAssistantOutputEnvelopeV2):taskAssistantOutputEnvelopeSize], expectedProjectionSHA256) {
		return domain.NewError(domain.CodeInvalidState, "stored assistant output projection digest changed")
	}
	plaintext := envelope[taskAssistantOutputEnvelopeSize:]
	if len(plaintext) > MaxAssistantReplyBytes || !utf8.Valid(plaintext) || bytes.IndexByte(plaintext, 0) >= 0 {
		return domain.NewError(domain.CodeInvalidState, "stored assistant output could not be opened")
	}
	digest := sha256.Sum256(plaintext)
	if !bytes.Equal(digest[:], expectedSHA256) {
		return domain.NewError(domain.CodeInvalidState, "stored assistant output digest changed")
	}
	return nil
}

const taskAssistantOutputExpiryEnvelopeV1 = "MTE1"
const taskAssistantOutputExpiryEnvelopeSize = len(taskAssistantOutputExpiryEnvelopeV1) + 2*sha256.Size

// SealTaskAssistantOutputExpiryProof replaces an expired body with an
// identity-bound proof that preserves the source and projection digests.
func SealTaskAssistantOutputExpiryProof(sealer *Sealer, identity TaskAssistantOutputIdentity,
	expectedSHA256, expectedProjectionSHA256 []byte) ([]byte, error) {
	if sealer == nil || len(expectedSHA256) != sha256.Size || len(expectedProjectionSHA256) != sha256.Size {
		return nil, domain.InvalidArgument("task_assistant_output", "assistant output expiry proof is invalid")
	}
	aad, err := taskAssistantOutputAAD(identity)
	if err != nil {
		return nil, err
	}
	envelope := make([]byte, 0, taskAssistantOutputExpiryEnvelopeSize)
	envelope = append(envelope, taskAssistantOutputExpiryEnvelopeV1...)
	envelope = append(envelope, expectedSHA256...)
	envelope = append(envelope, expectedProjectionSHA256...)
	ciphertext, err := sealer.SealWithAAD(envelope, aad)
	if err != nil {
		return nil, domain.NewError(domain.CodeInternal, "assistant output expiry proof could not be encrypted")
	}
	return ciphertext, nil
}

// VerifyTaskAssistantOutputExpiryProof authenticates both retained digests
// and the output identity without restoring the expired source body.
func VerifyTaskAssistantOutputExpiryProof(sealer *Sealer, identity TaskAssistantOutputIdentity, ciphertext,
	expectedSHA256, expectedProjectionSHA256 []byte) error {
	if sealer == nil || len(expectedSHA256) != sha256.Size || len(expectedProjectionSHA256) != sha256.Size ||
		len(ciphertext) != taskAssistantOutputExpiryEnvelopeSize+28 {
		return domain.NewError(domain.CodeInvalidState, "stored assistant output expiry proof is invalid")
	}
	aad, err := taskAssistantOutputAAD(identity)
	if err != nil {
		return err
	}
	envelope, err := sealer.OpenWithAAD(ciphertext, aad)
	if err != nil || len(envelope) != taskAssistantOutputExpiryEnvelopeSize ||
		string(envelope[:len(taskAssistantOutputExpiryEnvelopeV1)]) != taskAssistantOutputExpiryEnvelopeV1 ||
		!bytes.Equal(envelope[len(taskAssistantOutputExpiryEnvelopeV1):len(taskAssistantOutputExpiryEnvelopeV1)+sha256.Size], expectedSHA256) ||
		!bytes.Equal(envelope[len(taskAssistantOutputExpiryEnvelopeV1)+sha256.Size:], expectedProjectionSHA256) {
		return domain.NewError(domain.CodeInvalidState, "stored assistant output expiry proof could not be authenticated")
	}
	return nil
}
