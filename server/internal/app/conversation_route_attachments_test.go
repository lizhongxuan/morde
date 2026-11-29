package app

import (
	"encoding/json"
	"strings"
	"testing"

	"morde/server/internal/domain/task"
)

func TestConversationRouteClassifiesBoundAttachmentsAsAvailableToTask(t *testing.T) {
	value := ConversationRouteContext{
		ActorID: "u1234567", Content: "Compare the two attached reports and cite the pages.",
		CurrentMessageHasAttachments: true, CurrentMessageAttachmentCount: 2,
	}
	req, err := ConversationRouteModelRequest(value)
	if err != nil {
		t.Fatal(err)
	}
	var input struct {
		HasAttachments  bool `json:"current_message_has_attachments"`
		AttachmentCount int  `json:"current_message_attachment_count"`
	}
	if err := json.Unmarshal([]byte(req.Input[0].Text), &input); err != nil || !input.HasAttachments || input.AttachmentCount != 2 {
		t.Fatalf("classifier should see both bound attachments: %+v, %v", input, err)
	}
	if !strings.Contains(req.Instructions, "attachment reader") {
		t.Fatal("classifier is not told where attachment-backed work runs")
	}

	for _, tc := range []struct {
		name, response string
		attachments    bool
		want           ConversationRouteAction
		invalid        bool
	}{
		{"old false reply", `{"action":"reply","reply":"I cannot see any attachments."}`, true, "", true},
		{"attachment reading", `{"action":"new","file_delivery_intent":"none"}`, true, ConversationRouteNew, false},
		{"genuine ambiguity", `{"action":"clarify","question":"Which metric should I compare?"}`, true, ConversationRouteClarify, false},
		{"ordinary text", `{"action":"reply","reply":"8 hours 30 minutes."}`, false, ConversationRouteReply, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			route := value
			if !tc.attachments {
				route.CurrentMessageHasAttachments, route.CurrentMessageAttachmentCount = false, 0
			}
			got := ParseConversationRouteDecisionForContext(tc.response, route)
			if got.InvalidOutput != tc.invalid || (!tc.invalid && got.Action != tc.want) ||
				(tc.want == ConversationRouteNew && got.FileDeliveryIntent != task.FileDeliveryNone) {
				t.Fatalf("route decision = %+v", got)
			}
		})
	}
}
