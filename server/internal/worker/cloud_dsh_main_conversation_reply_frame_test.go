package worker

import (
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
