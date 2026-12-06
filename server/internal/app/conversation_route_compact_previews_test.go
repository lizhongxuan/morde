package app

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"morde/server/internal/domain/conversation"
	"morde/server/internal/domain/task"
)

func TestCompactPriorRequestPreviewsPreserveRelevantRoutingEvidence(t *testing.T) {
	long := strings.Repeat("需要保留的历史请求内容。", 180)
	short := strings.Repeat("较短的历史请求。", 40)
	value := ConversationRouteContext{
		ActorID: "u1234567", Content: "继续", PreviousMessageID: "m0000002", ReferenceTaskID: "q1234567",
		RequestCandidates: []ConversationRouteRequestCandidate{
			{MessageID: "m0000001", Sequence: 1, Content: long, RoutingStatus: conversation.RoutingFailed},
			{MessageID: "m0000002", Sequence: 2, Content: long, RoutingStatus: conversation.RoutingFailed},
			{MessageID: "m0000003", Sequence: 3, Content: long, RoutingStatus: conversation.RoutingFailed, SameAuthorization: true},
			{MessageID: "m0000004", Sequence: 4, Content: long, RoutingStatus: conversation.RoutingRouted,
				TaskID: "q1234567", TaskStatus: task.StatusRunning},
			{MessageID: "m0000005", Sequence: 5, Content: short, RoutingStatus: conversation.RoutingFailed},
		},
		Candidates: []ConversationRouteCandidate{{TaskID: "q1234567", InitiatorID: "u1234567", Objective: "选中的任务", Status: task.StatusRunning, Revision: 1}},
	}
	legacy, err := ConversationRouteModelRequest(value)
	if err != nil {
		t.Fatal(err)
	}
	value.CompactPriorRequestPreviews = true
	compact, err := ConversationRouteModelRequest(value)
	if err != nil {
		t.Fatal(err)
	}
	var input struct {
		HistoryIncomplete bool `json:"history_incomplete"`
		PriorRequests     []struct {
			MessageID string `json:"message_id"`
			Content   string `json:"content"`
			Truncated bool   `json:"content_truncated"`
			Joinable  bool   `json:"joinable"`
		} `json:"prior_requests"`
	}
	if err := json.Unmarshal([]byte(compact.Input[0].Text), &input); err != nil {
		t.Fatal(err)
	}
	if !input.HistoryIncomplete || !strings.Contains(compact.Instructions, "morde_current_conversation_history_search") ||
		len(input.PriorRequests) != len(value.RequestCandidates) || input.PriorRequests[0].MessageID != "m0000001" ||
		!input.PriorRequests[0].Truncated || input.PriorRequests[0].Joinable ||
		len(input.PriorRequests[0].Content) > conversationRouteInactiveRequestPreviewBytes ||
		input.PriorRequests[4].Content != short || input.PriorRequests[4].Truncated {
		t.Fatalf("unmatched prior request lost its identity, scope, or incomplete-history marker: %+v", input)
	}
	for index := 1; index < len(input.PriorRequests); index++ {
		want, _ := conversationRouteTextPreview(value.RequestCandidates[index].Content)
		if input.PriorRequests[index].Content != want {
			t.Fatalf("previous, authorized, or selected Task request %d was shortened", index)
		}
	}
	if value.RequestCandidates[0].Content != long || len(compact.Input[0].Text) >= len(legacy.Input[0].Text) {
		t.Fatal("compaction mutated the original context or did not reduce the model input")
	}
}

func TestCompactPriorRequestPreviewsReduceLargeSyntheticCandidateSet(t *testing.T) {
	value := ConversationRouteContext{ActorID: "u1234567", Content: "简短问题"}
	for i := 1; i <= 51; i++ {
		content := "简短的历史请求"
		if i <= 17 {
			content = strings.Repeat("历史请求和约束内容。", 100)
		}
		value.RequestCandidates = append(value.RequestCandidates, ConversationRouteRequestCandidate{
			MessageID: fmt.Sprintf("m%07d", i), Sequence: int64(i), Content: content, RoutingStatus: conversation.RoutingFailed,
		})
	}
	legacy, err := ConversationRouteModelRequest(value)
	if err != nil {
		t.Fatal(err)
	}
	value.CompactPriorRequestPreviews = true
	compact, err := ConversationRouteModelRequest(value)
	if err != nil {
		t.Fatal(err)
	}
	if compactBytes, originalBytes := len(compact.Input[0].Text), len(legacy.Input[0].Text); compactBytes*2 >= originalBytes {
		t.Fatalf("synthetic candidate projection did not shrink by at least half: before=%d after=%d", originalBytes, compactBytes)
	} else {
		t.Logf("synthetic route input bytes: before=%d after=%d", originalBytes, compactBytes)
	}
}
