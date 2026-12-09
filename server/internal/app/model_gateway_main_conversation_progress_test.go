package app

import (
	"crypto/sha256"
	"testing"
)

func TestMainConversationModelPartialReceiptIsSealedAndCannotMasqueradeAsFinal(t *testing.T) {
	sealer, err := NewSealer(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	identity := ConversationMainAgentIdentity{ServiceInstanceID: "test-instance", OwnerID: "owner_1", ActorID: "actor_1", ConversationID: "conversation_1", SessionID: "session_1"}
	partial := ModelResponse{Text: `{"action":"reply","reply":"first `, StopReason: "length", KnownTextTruncation: true,
		ProviderReportedModel: "local-fixture", Usage: ModelUsage{Known: true, InputTokens: 12, OutputTokens: 8}}
	plain, err := encodeMainConversationModelResponse(partial, 1)
	if err != nil {
		t.Fatal(err)
	}
	aad, err := mainConversationModelAAD(identity, "message_1", "call_1", 7)
	if err != nil {
		t.Fatal(err)
	}
	cipher, err := sealer.SealWithAAD(plain, aad)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(plain)
	record := MainConversationModelRecord{State: "settled", CallID: "call_1", ThroughSequence: 7, Ciphertext: cipher, Digest: digest[:]}
	resumed, err := openMainConversationModelResponse(sealer, identity, "message_1", record)
	if err != nil || resumed.Text != partial.Text || !resumed.KnownTextTruncation || resumed.StopReason != "length" ||
		resumed.ProviderReportedModel != partial.ProviderReportedModel || ValidDSHModelResponse(resumed) {
		t.Fatalf("partial receipt = %+v err=%v", resumed, err)
	}
	if _, err := openMainConversationModelResponse(sealer, identity, "message_other", record); err == nil {
		t.Fatal("partial receipt decrypted under a different message")
	}
	partial.ContinueTaskOutputLimit = true
	if _, err := encodeMainConversationModelResponse(partial, 1); err == nil {
		t.Fatal("ambiguous text and tool truncation flags were accepted")
	}
}

func TestMainConversationDiscardedToolBatchReceiptHasNoToolCalls(t *testing.T) {
	response := ModelResponse{StopReason: "length", ContinueTaskOutputLimit: true, TruncatedToolCall: true,
		ProviderReportedModel: "local-fixture", Usage: ModelUsage{Known: true, InputTokens: 12, OutputTokens: 8}}
	data, err := encodeMainConversationModelResponse(response, 1)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := decodeMainConversationModelResponse(data)
	if err != nil || !restored.TruncatedToolCall || !restored.ContinueTaskOutputLimit || len(restored.ToolCalls) != 0 {
		t.Fatalf("discarded tool receipt = %+v err=%v", restored, err)
	}
	response.ToolCalls = []ModelToolCall{{CallID: "bad_call", Name: "morde_web_search", Arguments: `{"query":"do not send"}`}}
	if _, err := encodeMainConversationModelResponse(response, 1); err == nil {
		t.Fatal("truncated tool arguments were accepted")
	}
	if _, err := decodeMainConversationModelResponse([]byte(`{"version":1,"response":{},"unknown":true}`)); err == nil {
		t.Fatal("unexpected envelope fields were accepted")
	}
}
