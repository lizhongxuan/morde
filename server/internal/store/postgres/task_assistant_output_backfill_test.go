package postgres

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestSanitizeLegacyTaskAssistantMessageEventRemovesText(t *testing.T) {
	const secret = "synthetic-event-secret-4c9d"
	got, err := sanitizeLegacyTaskAssistantMessageEvent("q1234567", `{"role":"assistant","message_id":"m1234567","turn_id":"s1234567","task_revision":3,"done":true,"delta":"`+secret+`","content":"`+secret+`","extra":"`+secret+`"}`)
	if err != nil {
		t.Fatalf("sanitizeLegacyTaskAssistantMessageEvent(): %v", err)
	}
	if strings.Contains(string(got), secret) || strings.Contains(string(got), "delta") || strings.Contains(string(got), "content") || strings.Contains(string(got), "extra") {
		t.Fatalf("sanitized event retained source text or unapproved fields: %s", got)
	}
	var value map[string]any
	if err := json.Unmarshal(got, &value); err != nil {
		t.Fatalf("unmarshal sanitized event: %v", err)
	}
	if len(value) != 5 || value["role"] != "assistant" || value["message_id"] != "m1234567" ||
		value["turn_id"] != "s1234567" || value["task_revision"] != float64(3) || value["done"] != true {
		t.Fatalf("unexpected sanitized event metadata: %#v", value)
	}
}

func TestSanitizeLegacyTaskAssistantMessageEventRejectsInvalidIdentity(t *testing.T) {
	cases := map[string]struct{ taskID, payload string }{
		"invalid task":     {"bad", `{"role":"assistant","message_id":"m1234567","turn_id":"s1234567"}`},
		"invalid json":     {"q1234567", `{`},
		"invalid role":     {"q1234567", `{"role":"user","message_id":"m1234567","turn_id":"s1234567"}`},
		"missing message":  {"q1234567", `{"role":"assistant","turn_id":"s1234567"}`},
		"invalid turn":     {"q1234567", `{"role":"assistant","message_id":"m1234567","turn_id":"bad"}`},
		"invalid revision": {"q1234567", `{"role":"assistant","message_id":"m1234567","turn_id":"s1234567","task_revision":-1}`},
		"invalid done":     {"q1234567", `{"role":"assistant","message_id":"m1234567","turn_id":"s1234567","done":"yes"}`},
	}
	for name, test := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := sanitizeLegacyTaskAssistantMessageEvent(test.taskID, test.payload); err == nil {
				t.Fatal("sanitizeLegacyTaskAssistantMessageEvent() accepted invalid identity")
			}
		})
	}
}
