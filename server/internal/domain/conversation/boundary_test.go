package conversation

import (
	"fmt"
	"strings"
	"testing"

	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
)

func TestMainConversationRequiresConsistentSelection(t *testing.T) {
	cases := []struct {
		name  string
		value MainConversation
		valid bool
	}{
		{name: "ready", value: MainConversation{Status: MainConversationReady, ConversationID: "c1234567", Version: 1}, valid: true},
		{name: "not selected", value: MainConversation{Status: MainConversationUninitialized}, valid: true},
		{name: "selection required", value: MainConversation{Status: MainConversationSelectionRequired}, valid: true},
		{name: "ready without conversation", value: MainConversation{Status: MainConversationReady, Version: 1}},
		{name: "ready without version", value: MainConversation{Status: MainConversationReady, ConversationID: "c1234567"}},
		{name: "uninitialized with conversation", value: MainConversation{Status: MainConversationUninitialized, ConversationID: "c1234567"}},
		{name: "selection required with version", value: MainConversation{Status: MainConversationSelectionRequired, Version: 1}},
		{name: "negative version", value: MainConversation{Status: MainConversationReady, ConversationID: "c1234567", Version: -1}},
		{name: "unknown status", value: MainConversation{Status: "unknown"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.value.Validate()
			if (err == nil) != tc.valid {
				t.Fatalf("validation error = %v, want valid=%v", err, tc.valid)
			}
			if err != nil && domain.CodeOf(err) != domain.CodeInvalidArgument {
				t.Fatalf("validation error code = %q", domain.CodeOf(err))
			}
		})
	}
}

func TestHistoryImportEnforcesAggregateTextAndAttachmentLimits(t *testing.T) {
	value := validHistoryImport()
	value.Messages = make([]HistoryMessage, MaxHistoryImportTotalBytes/MaxHistoryImportMessageBytes)
	for index := range value.Messages {
		value.Messages[index] = HistoryMessage{SourceMessageID: fmt.Sprintf("message-%d", index), Role: RoleUser, Content: strings.Repeat("x", MaxHistoryImportMessageBytes)}
	}
	if err := ValidateHistoryImport(value); err != nil {
		t.Fatalf("batch at total byte limit rejected: %v", err)
	}
	value.Messages = append(value.Messages, HistoryMessage{SourceMessageID: "overflow", Role: RoleAssistant, Content: "x"})
	if err := ValidateHistoryImport(value); domain.CodeOf(err) != domain.CodeRequestTooLarge {
		t.Fatalf("aggregate byte overflow = %v, want request_too_large", err)
	}

	value = validHistoryImport()
	value.Messages = make([]HistoryMessage, MaxHistoryImportTotalAttachments/MaxHistoryImportAttachments+1)
	for index := range value.Messages {
		message := HistoryMessage{SourceMessageID: fmt.Sprintf("message-%d", index), Role: RoleUser, Content: "x"}
		for attachment := 0; attachment < MaxHistoryImportAttachments; attachment++ {
			message.AttachmentIDs = append(message.AttachmentIDs, fmt.Sprintf("pa_%032x", index*MaxHistoryImportAttachments+attachment))
		}
		value.Messages[index] = message
	}
	if err := ValidateHistoryImport(value); domain.CodeOf(err) != domain.CodeInvalidArgument {
		t.Fatalf("aggregate attachment overflow = %v, want invalid argument", err)
	}
}

func TestHistoryImportRejectsAmbiguousAttachmentsAndInvalidTitle(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*HistoryImport)
	}{
		{name: "duplicate attachment", mutate: func(v *HistoryImport) {
			v.Messages[0].AttachmentIDs = append(v.Messages[0].AttachmentIDs, v.Messages[0].AttachmentIDs[0])
		}},
		{name: "too many attachments on one message", mutate: func(v *HistoryImport) { v.Messages[0].AttachmentIDs = make([]string, MaxHistoryImportAttachments+1) }},
		{name: "missing message source id", mutate: func(v *HistoryImport) { v.Messages[0].SourceMessageID = "" }},
		{name: "control in source id", mutate: func(v *HistoryImport) { v.SourceConversationID = "chat\nother" }},
		{name: "invalid utf8 title", mutate: func(v *HistoryImport) { v.Title = string([]byte{0xff}) }},
		{name: "title contains nul", mutate: func(v *HistoryImport) { v.Title = "title\x00hidden" }},
		{name: "title exceeds rune limit", mutate: func(v *HistoryImport) { v.Title = strings.Repeat("文", 121) }},
		{name: "no messages", mutate: func(v *HistoryImport) { v.Messages = nil }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			value := validHistoryImport()
			tc.mutate(&value)
			if err := ValidateHistoryImport(value); domain.CodeOf(err) != domain.CodeInvalidArgument {
				t.Fatalf("validation error = %v, want invalid argument", err)
			}
		})
	}
}

func TestToolActivityRejectsUnknownToolOrStepState(t *testing.T) {
	for _, tool := range []string{"web_search", "web_read"} {
		for _, status := range []task.StepStatus{task.StepQueued, task.StepRunning, task.StepWaitingUser, task.StepSucceeded, task.StepFailed, task.StepCancelled, task.StepUnknown} {
			if !(ToolActivity{Tool: tool, Status: status}).Valid() {
				t.Errorf("valid tool activity rejected: %s %s", tool, status)
			}
		}
	}
	if (ToolActivity{Tool: "shell", Status: task.StepRunning}).Valid() || (ToolActivity{Tool: "web_read", Status: "invalid"}).Valid() {
		t.Fatal("unknown activity was accepted")
	}
}
