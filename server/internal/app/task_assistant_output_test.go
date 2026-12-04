package app

import (
	"bytes"
	"strings"
	"testing"
)

func taskAssistantOutputTestIdentity() TaskAssistantOutputIdentity {
	return TaskAssistantOutputIdentity{Kind: taskAssistantOutputKindMessage, OwnerID: "u1234567", TaskID: "q1234567",
		ConversationID: "c1234567", MessageID: "m1234567", TaskRevision: 4}
}

func taskAssistantOutputTestSealer(t *testing.T) *Sealer {
	t.Helper()
	sealer, err := NewSealer(bytes.Repeat([]byte{0x5a}, 32))
	if err != nil {
		t.Fatalf("NewSealer(): %v", err)
	}
	return sealer
}

func TestSealTaskAssistantOutputEncryptsAndRedactsWholeBody(t *testing.T) {
	sealer := taskAssistantOutputTestSealer(t)
	identity := taskAssistantOutputTestIdentity()
	// The assignment is assembled from separately received stream fragments;
	// callers must join the complete response before applying the projection.
	fragments := []string{"完成检查。\napi_", "key=split-secret-token-42\n保留安全说明。"}
	plaintext := strings.Join(fragments, "")
	record, err := SealTaskAssistantOutput(sealer, identity, plaintext)
	if err != nil {
		t.Fatalf("SealTaskAssistantOutput(): %v", err)
	}
	if strings.Contains(record.Projection, "split-secret-token-42") || !strings.Contains(record.Projection, "[已隐藏]") {
		t.Fatalf("projection did not redact the full joined output: %q", record.Projection)
	}
	if bytes.Contains(record.Ciphertext, []byte("split-secret-token-42")) || bytes.Contains(record.Ciphertext, []byte("api_key")) {
		t.Fatal("ciphertext contains source output")
	}
	opened, err := OpenTaskAssistantOutput(sealer, identity, record)
	if err != nil || opened != plaintext {
		t.Fatalf("OpenTaskAssistantOutput() = %q, %v; want exact original", opened, err)
	}
}

func TestOpenTaskAssistantOutputRejectsIdentitySubstitution(t *testing.T) {
	sealer := taskAssistantOutputTestSealer(t)
	identity := taskAssistantOutputTestIdentity()
	record, err := SealTaskAssistantOutput(sealer, identity, "safe output")
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]func(*TaskAssistantOutputIdentity){
		"owner":        func(value *TaskAssistantOutputIdentity) { value.OwnerID = "u7654321" },
		"task":         func(value *TaskAssistantOutputIdentity) { value.TaskID = "q7654321" },
		"message":      func(value *TaskAssistantOutputIdentity) { value.MessageID = "m7654321" },
		"conversation": func(value *TaskAssistantOutputIdentity) { value.ConversationID = "c7654321" },
		"revision":     func(value *TaskAssistantOutputIdentity) { value.TaskRevision++ },
		"kind":         func(value *TaskAssistantOutputIdentity) { value.Kind = taskAssistantOutputKindSnapshot },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			changed := identity
			mutate(&changed)
			if _, err := OpenTaskAssistantOutput(sealer, changed, record); err == nil {
				t.Fatal("OpenTaskAssistantOutput() accepted ciphertext with a different identity")
			}
		})
	}
}

func TestOpenTaskAssistantOutputRejectsCiphertextDigestAndProjectionChanges(t *testing.T) {
	sealer := taskAssistantOutputTestSealer(t)
	identity := taskAssistantOutputTestIdentity()
	record, err := SealTaskAssistantOutput(sealer, identity, "api_key=secret-value")
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]func(*TaskAssistantOutputRecord){
		"ciphertext": func(value *TaskAssistantOutputRecord) { value.Ciphertext[len(value.Ciphertext)-1] ^= 1 },
		"digest":     func(value *TaskAssistantOutputRecord) { value.SHA256[0] ^= 1 },
		"projection": func(value *TaskAssistantOutputRecord) { value.Projection += "altered" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			changed := TaskAssistantOutputRecord{Projection: record.Projection,
				Ciphertext: append([]byte(nil), record.Ciphertext...), SHA256: append([]byte(nil), record.SHA256...),
				ProjectionSHA256: append([]byte(nil), record.ProjectionSHA256...)}
			mutate(&changed)
			if _, err := OpenTaskAssistantOutput(sealer, identity, changed); err == nil {
				t.Fatal("OpenTaskAssistantOutput() accepted a modified record")
			}
		})
	}
}

func TestTaskAssistantOutputExpiryProofAuthenticatesRetainedDigests(t *testing.T) {
	sealer := taskAssistantOutputTestSealer(t)
	identity := taskAssistantOutputTestIdentity()
	record, err := SealTaskAssistantOutput(sealer, identity, "api_key=expiry-proof-secret")
	if err != nil {
		t.Fatal(err)
	}
	proof, err := SealTaskAssistantOutputExpiryProof(sealer, identity, record.SHA256, record.ProjectionSHA256)
	if err != nil {
		t.Fatal(err)
	}
	if len(proof) != taskAssistantOutputExpiryEnvelopeSize+28 {
		t.Fatalf("expiry proof bytes=%d, want %d", len(proof), taskAssistantOutputExpiryEnvelopeSize+28)
	}
	if bytes.Contains(proof, []byte("expiry-proof-secret")) {
		t.Fatal("expiry proof retained the expired source body")
	}
	if err := VerifyTaskAssistantOutputExpiryProof(sealer, identity, proof, record.SHA256, record.ProjectionSHA256); err != nil {
		t.Fatalf("VerifyTaskAssistantOutputExpiryProof(): %v", err)
	}
	wrongProjection := append([]byte(nil), record.ProjectionSHA256...)
	wrongProjection[0] ^= 1
	if err := VerifyTaskAssistantOutputExpiryProof(sealer, identity, proof, record.SHA256, wrongProjection); err == nil {
		t.Fatal("expiry proof accepted a changed projection digest")
	}
}

func TestTaskAssistantOutputRejectsInvalidIdentityAndPlaintext(t *testing.T) {
	sealer := taskAssistantOutputTestSealer(t)
	identity := taskAssistantOutputTestIdentity()
	invalidIdentities := []TaskAssistantOutputIdentity{
		{},
		{Kind: taskAssistantOutputKindMessage, OwnerID: "invalid", TaskID: "q1234567", ConversationID: "c1234567", MessageID: "m1234567"},
		{Kind: taskAssistantOutputKindMessage, OwnerID: "u1234567", TaskID: "invalid", ConversationID: "c1234567", MessageID: "m1234567"},
		{Kind: taskAssistantOutputKindMessage, OwnerID: "u1234567", TaskID: "q1234567", ConversationID: "invalid", MessageID: "m1234567"},
		{Kind: taskAssistantOutputKindMessage, OwnerID: "u1234567", TaskID: "q1234567", ConversationID: "c1234567", MessageID: "invalid"},
		{Kind: taskAssistantOutputKindMessage, OwnerID: "u1234567", TaskID: "q1234567", ConversationID: "c1234567", MessageID: "m1234567", TaskRevision: -1},
		{Kind: "unknown", OwnerID: "u1234567", TaskID: "q1234567", ConversationID: "c1234567", MessageID: "m1234567"},
		{Kind: taskAssistantOutputKindResult, OwnerID: "u1234567", TaskID: "q1234567", ConversationID: "c1234567", MessageID: "m1234567"},
	}
	for index, invalid := range invalidIdentities {
		if _, err := SealTaskAssistantOutput(sealer, invalid, "content"); err == nil {
			t.Errorf("SealTaskAssistantOutput() accepted invalid identity %d", index)
		}
	}
	if _, err := SealTaskAssistantOutput(nil, identity, "content"); err == nil {
		t.Fatal("SealTaskAssistantOutput() accepted a nil sealer")
	}
	for name, plaintext := range map[string]string{
		"oversized":    strings.Repeat("x", MaxAssistantReplyBytes+1),
		"invalid utf8": string([]byte{0xff}),
		"nul":          "before\x00after",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := SealTaskAssistantOutput(sealer, identity, plaintext); err == nil {
				t.Fatal("SealTaskAssistantOutput() accepted invalid plaintext")
			}
		})
	}
	if _, err := OpenTaskAssistantOutput(nil, identity, TaskAssistantOutputRecord{}); err == nil {
		t.Fatal("OpenTaskAssistantOutput() accepted a nil sealer")
	}
}
