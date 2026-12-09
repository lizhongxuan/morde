package worker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
)

func TestCloudDSHMainConversationAcceptsOnlyBoundedReplyDescriptors(t *testing.T) {
	frame := map[string]any{"type": "main_conversation_settled", "context_role": cloudDSHMainConversationRole,
		"conversation_id": "c1234567", "owner_id": "u1234567", "actor_id": "u1234567", "agent_id": "main_agent_123456",
		"generation": 1, "session_id": "main_session_123456", "message_id": "m1234567", "authorization_version": 1,
		"through_seq": 9, "result_bytes": 3_300_000, "result_sha256": strings.Repeat("a", 64)}
	encode := func(value map[string]any) []byte {
		t.Helper()
		result, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	decoded, err := decodeCloudDSHMainConversationFrame(encode(frame))
	if err != nil || decoded.ResultBytes == nil || *decoded.ResultBytes != 3_300_000 || decoded.ResultSHA256 != strings.Repeat("a", 64) {
		t.Fatalf("valid descriptor: %+v err=%v", decoded, err)
	}
	for name, change := range map[string]func(map[string]any){
		"inline and descriptor": func(value map[string]any) { value["result"] = "duplicate" },
		"small output":          func(value map[string]any) { value["result_bytes"] = 16 * 1024 },
		"unsafe integer":        func(value map[string]any) { value["result_bytes"] = int64(1 << 53) },
		"uppercase digest":      func(value map[string]any) { value["result_sha256"] = strings.Repeat("A", 64) },
		"missing digest":        func(value map[string]any) { delete(value, "result_sha256") },
	} {
		t.Run(name, func(t *testing.T) {
			value := make(map[string]any, len(frame))
			for key, item := range frame {
				value[key] = item
			}
			change(value)
			if _, err := decodeCloudDSHMainConversationFrame(encode(value)); err == nil {
				t.Fatal("invalid settlement descriptor was accepted")
			}
		})
	}
	frame["server_instance_id"] = "00000000-0000-4000-8000-000000000001"
	frame["runtime_id"], frame["runtime_generation"], frame["runtime_sequence"] = "runtime_123456", 1, 1
	var outer map[string]json.RawMessage
	if err := json.Unmarshal(encode(frame), &outer); err != nil || !validCloudDSHMainConversationRuntimeFrame("main_conversation_settled", outer) {
		t.Fatalf("account runtime rejected valid descriptor: %v", err)
	}
}

func TestCloudDSHMainConversationGateResolutionAckRequiresExactTurnAndCheckpointFence(t *testing.T) {
	digest := sha256.Sum256([]byte("gate resolution checkpoint"))
	frame := map[string]any{"type": "tool_gate_resolution_ack", "context_role": cloudDSHMainConversationRole,
		"conversation_id": "c1234567", "owner_id": "u1234567", "actor_id": "u1234567", "agent_id": "main_agent_123456",
		"generation": 2, "session_id": "main_session_123456", "message_id": "m1234567", "authorization_version": 4,
		"request_id": "r1234567", "state_version": 3, "through_seq": 19, "checkpoint_digest": hex.EncodeToString(digest[:])}
	encode := func(value map[string]any) []byte {
		t.Helper()
		result, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	decoded, err := decodeCloudDSHMainConversationFrame(encode(frame))
	if err != nil || decoded.Type != "tool_gate_resolution_ack" || decoded.RequestID != "r1234567" ||
		decoded.StateVersion != 3 || decoded.Through == nil || *decoded.Through != 19 {
		t.Fatalf("valid gate ACK decode = %+v err=%v", decoded, err)
	}
	outer := make(map[string]any, len(frame)+4)
	for key, value := range frame {
		outer[key] = value
	}
	outer["server_instance_id"], outer["runtime_id"], outer["runtime_generation"], outer["runtime_sequence"] =
		"00000000-0000-4000-8000-000000000001", "runtime_123456", 2, 9
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(encode(outer), &raw); err != nil || !validCloudDSHMainConversationRuntimeFrame("tool_gate_resolution_ack", raw) {
		t.Fatalf("account runtime rejected valid gate ACK: %v", err)
	}
	for name, change := range map[string]func(map[string]any){
		"unsafe state":    func(value map[string]any) { value["state_version"] = int64(1 << 53) },
		"bad digest":      func(value map[string]any) { value["checkpoint_digest"] = strings.Repeat("A", 64) },
		"missing request": func(value map[string]any) { delete(value, "request_id") },
	} {
		t.Run(name, func(t *testing.T) {
			mutated := make(map[string]any, len(outer))
			for key, value := range outer {
				mutated[key] = value
			}
			change(mutated)
			var raw map[string]json.RawMessage
			if err := json.Unmarshal(encode(mutated), &raw); err != nil {
				t.Fatal(err)
			}
			if validCloudDSHMainConversationRuntimeFrame("tool_gate_resolution_ack", raw) {
				t.Fatal("invalid gate ACK was accepted")
			}
		})
	}
	t.Run("wrong turn", func(t *testing.T) {
		mutated := make(map[string]any, len(frame))
		for key, value := range frame {
			mutated[key] = value
		}
		mutated["message_id"] = "m7654321"
		main := &cloudDSHAccountMainConversation{ctx: context.Background(), identity: cloudDSHMainConversationIdentity{
			ContextRole: cloudDSHMainConversationRole, ConversationID: "c1234567", OwnerID: "u1234567", ActorID: "u1234567",
			AgentID: "main_agent_123456", Generation: 2, SessionID: "main_session_123456"},
			messageID: "m1234567", authorizationVersion: 4, events: make(chan cloudDSHRead, 1)}
		main.events <- cloudDSHRead{frame: encode(mutated)}
		if _, err := main.read(context.Background()); err == nil {
			t.Fatal("gate ACK from another turn was accepted")
		}
	})
}
