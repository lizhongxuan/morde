package app

import (
	"strings"
	"testing"
)

func TestCheckpointInboxSplicesBindModeToMessage(t *testing.T) {
	payload := []byte(`{"events":[
{"seq":4,"type":"agent/inbox/spliced","data":{"target":"next-step","start":0,"inserted":[{"id":"m1234567","role":"user","content":"补充要求","source":{"kind":"user"}}]}},
{"seq":5,"type":"agent/inbox/spliced","data":{"target":"next-turn","start":0,"inserted":[{"id":"m2345678","role":"user","content":[{"type":"text","text":"follow up"},{"type":"text","text":"[MORDE_TASK_ATTACHMENT_IDS_V1:pa_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa]"}],"source":{"kind":"user"}}]}}
]}`)
	splices, invalid := checkpointInboxSplices(payload)
	if invalid || len(splices) != 2 || splices[0].Sequence != 4 || splices[0].Target != "next-step" ||
		len(splices[0].Messages) != 1 || splices[0].Messages[0].ID != "m1234567" ||
		splices[0].Messages[0].Mode != AgentMessageDeliverySteer || splices[0].Messages[0].Content != "补充要求" ||
		splices[1].Sequence != 5 || splices[1].Messages[0].Mode != AgentMessageDeliveryFollowup ||
		splices[1].Messages[0].Content != "follow up" || len(splices[1].Messages[0].AttachmentIDs) != 1 {
		t.Fatalf("inbox delivery evidence = %#v, invalid=%t", splices, invalid)
	}
}

func TestCheckpointInboxSplicesRejectInvalidServerMessage(t *testing.T) {
	for _, payload := range []string{
		`{"events":[{"seq":1,"type":"agent/inbox/spliced","data":{"target":"later","start":0,"inserted":[]}}]}`,
		`{"events":[{"type":"agent/inbox/spliced","data":{"target":"next-step","start":0,"inserted":[]}}]}`,
		`{"events":[{"seq":1,"type":"agent/inbox/spliced","data":{"target":"next-step","start":0,"inserted":[{"id":"m1234567","role":"assistant","content":"bad","source":{"kind":"user"}}]}}]}`,
	} {
		if _, invalid := checkpointInboxSplices([]byte(payload)); !invalid {
			t.Fatalf("accepted invalid inbox splice: %s", payload)
		}
	}
}

func TestCheckpointMessagesKeepGateResolutionOutOfConversationDelivery(t *testing.T) {
	payload := `{"events":[
{"seq":1,"type":"user/message","data":{"id":"m1234567","role":"user","content":"Please proceed."}},
{"seq":2,"type":"user/message","data":{"id":"morde_gate_r1234567_1","role":"user","content":"Worker recorded the decision.",
"source":{"kind":"plugin","plugin":"morde-gate-resolution","gate":{"request_id":"r1234567"},"state_version":1,
"resolution_signature":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}}}
]}`
	messages, invalid := checkpointConversationMessages([]byte(payload))
	if invalid || len(messages) != 1 || messages[0].ID != "m1234567" {
		t.Fatalf("conversation delivery evidence = %#v, invalid=%t", messages, invalid)
	}
	for _, bad := range []string{
		strings.Replace(payload, "morde_gate_r1234567_1", "morde_gate_r1234567_2", 1),
		strings.Replace(payload, "morde-gate-resolution", "unknown-plugin", 1),
	} {
		if _, invalid := checkpointConversationMessages([]byte(bad)); !invalid {
			t.Fatalf("accepted invalid gate resolution message: %s", bad)
		}
	}
}
