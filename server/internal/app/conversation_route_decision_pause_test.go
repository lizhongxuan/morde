package app

import (
	"strings"
	"testing"

	"morde/server/internal/domain/task"
)

func TestConversationRoutePausePromptContract(t *testing.T) {
	value := ConversationRouteContext{
		ActorID:         "u1234567",
		Content:         "请暂停当前任务",
		ReferenceTaskID: "q1234567",
		Candidates: []ConversationRouteCandidate{
			{TaskID: "q1234567", InitiatorID: "u1234567", Objective: "整理发布报告", Status: task.StatusRunning, Revision: 1},
		},
	}
	mainReq, err := ConversationRouteMainAgentModelRequest(value)
	if err != nil {
		t.Fatal(err)
	}
	for _, required := range []string{"pause (", "never turn pause into stop", "pause, resume, or stop"} {
		if !strings.Contains(mainReq.Instructions, required) {
			t.Errorf("main Agent instructions missing %q", required)
		}
	}
	toolReq, err := ConversationRouteMainAgentToolModelRequest(value)
	if err != nil {
		t.Fatal(err)
	}
	for _, required := range []string{"pause (", "never turn pause into stop"} {
		if !strings.Contains(toolReq.Instructions, required) {
			t.Errorf("main Agent tool instructions missing %q", required)
		}
	}
}

func TestConversationRoutePauseRequiresUnambiguousPauseableTask(t *testing.T) {
	value := ConversationRouteContext{
		ActorID: "u1234567",
		Content: "暂停",
		Candidates: []ConversationRouteCandidate{
			{TaskID: "q1234567", InitiatorID: "u1234567", Objective: "准备发布报告", Status: task.StatusRunning, Revision: 2},
			{TaskID: "q7654321", InitiatorID: "u1234567", Objective: "整理产品测试", Status: task.StatusQueued, Revision: 3},
		},
	}
	output := `{"action":"pause","task_id":"q1234567"}`
	if got := ParseMainConversationRouteDecisionForContext(output, value); got.Action != ConversationRouteClarify {
		t.Fatalf("ambiguous pause was accepted: %+v", got)
	}

	value.Content = "请暂停准备发布报告"
	if got := ParseMainConversationRouteDecisionForContext(output, value); got.Action != ConversationRoutePause ||
		got.TaskID != "q1234567" || got.ExpectedRevision != 2 {
		t.Fatalf("explicit objective pause was rejected: %+v", got)
	}

	value.Content = "暂停准备发布报告和整理产品测试"
	if got := ParseMainConversationRouteDecisionForContext(output, value); got.Action != ConversationRouteClarify {
		t.Fatalf("overlapping objective pause was accepted: %+v", got)
	}

	value.Content = "请暂停 q1234567"
	if got := ParseMainConversationRouteDecisionForContext(output, value); got.Action != ConversationRoutePause ||
		got.TaskID != "q1234567" || got.ExpectedRevision != 2 {
		t.Fatalf("explicit task ID pause was rejected: %+v", got)
	}

	value.ReferenceTaskID = "q7654321"
	if got := ParseMainConversationRouteDecisionForContext(output, value); got.Action != ConversationRouteClarify {
		t.Fatalf("pause overrode selected ReferenceTaskID: %+v", got)
	}

	value.ReferenceTaskID = "q1234567"
	for _, nonPauseable := range []task.Status{task.StatusPaused, task.StatusWaitingUser, task.StatusPausing, task.StatusCancelling} {
		value.Candidates[0].Status = nonPauseable
		if got := ParseMainConversationRouteDecisionForContext(output, value); got.Action != ConversationRouteClarify {
			t.Errorf("non-pauseable status %q was accepted for pause: %+v", nonPauseable, got)
		}
	}

	// Single queued candidate with explicit selection works even when candidate set is incomplete.
	value.Candidates[0].Status = task.StatusQueued
	value.CandidateSetIncomplete = true
	if got := ParseMainConversationRouteDecisionForContext(output, value); got.Action != ConversationRoutePause || got.TaskID != "q1234567" {
		t.Fatalf("referenced queued task pause with incomplete candidates rejected: %+v", got)
	}
	value.ReferenceTaskID = ""
	if got := ParseMainConversationRouteDecisionForContext(output, value); got.Action != ConversationRouteClarify {
		t.Fatalf("unreferenced pause with incomplete candidates accepted: %+v", got)
	}
}

func TestMainConversationPauseToolEvidenceDecision(t *testing.T) {
	value := ConversationRouteContext{ActorID: "u1234567", Content: "请暂停 q1234567"}
	output := `{"action":"pause","task_id":"q1234567","expected_revision":4,"tool_evidence_call_id":"call_pause_1"}`
	got := ParseMainConversationRouteDecisionForContext(output, value)
	if got.InvalidOutput || got.Action != ConversationRoutePause || got.TaskID != "q1234567" ||
		got.ExpectedRevision != 4 || got.ToolEvidenceCallID != "call_pause_1" {
		t.Fatalf("valid tool-evidenced pause rejected: %+v", got)
	}
	for _, invalid := range []string{
		`{"action":"pause","task_id":"q1234567","tool_evidence_call_id":"call_pause_1"}`,
		`{"action":"pause","task_id":"q1234567","expected_revision":4,"tool_evidence_call_id":"call_pause_1","acknowledge":true}`,
		`{"action":"pause","task_id":"q1234567","expected_revision":4,"tool_evidence_call_id":"call_pause_1","file_delivery_intent":"none"}`,
		`{"action":"pause","task_id":"q1234567","expected_revision":4,"tool_evidence_call_id":"call_pause_1","reply":"paused"}`,
		`{"action":"pause","action":"stop","task_id":"q1234567","expected_revision":4,"tool_evidence_call_id":"call_pause_1"}`,
	} {
		if parsed := ParseMainConversationRouteDecisionForContext(invalid, value); !parsed.InvalidOutput {
			t.Errorf("malformed pause evidence accepted %s: %+v", invalid, parsed)
		}
	}
	value.ReferenceTaskID = "q7654321"
	if parsed := ParseMainConversationRouteDecisionForContext(output, value); parsed.Action != ConversationRouteClarify {
		t.Fatalf("tool-evidenced pause overrode ReferenceTaskID: %+v", parsed)
	}
}

func TestMainConversationEvidencePauseIntentGuard(t *testing.T) {
	tests := []struct {
		content string
		action  ConversationRouteAction
		want    bool
	}{
		{"请暂停 q1234567", ConversationRoutePause, true},
		{"请暂停 q1234567", ConversationRouteStop, false},
		{"能不能帮我暂停 q1234567？", ConversationRoutePause, true},
		{"能不能帮我暂停 q1234567？", ConversationRouteStop, false},
		{"Please pause q1234567", ConversationRoutePause, true},
		{"Please pause q1234567", ConversationRouteStop, false},
		{"Can you pause q1234567?", ConversationRoutePause, true},
		{"Can you pause q1234567?", ConversationRouteStop, false},
		{"看看进度后暂停任务", ConversationRoutePause, true},
		{"看看进度后暂停任务", ConversationRouteStop, false},
		{"帮我暂停 q1234567，不要取消", ConversationRoutePause, true},
		{"帮我暂停 q1234567，不要取消", ConversationRouteStop, false},
		{"暂停这个任务吗？", ConversationRoutePause, false},
		{"q1234567 暂停了吗", ConversationRoutePause, false},
		{"q1234567 暂停了吗？", ConversationRoutePause, false},
		{"不要暂停 q1234567", ConversationRoutePause, false},
		{"不要再暂停 q1234567", ConversationRoutePause, false},
		{"别停 q1234567", ConversationRoutePause, false},
		{"Don't pause q1234567", ConversationRoutePause, false},
		{"Pause q1234567 if it fails", ConversationRoutePause, false},
		{"这句话中的“暂停”是什么意思？", ConversationRoutePause, false},
		{"q1234567 进度怎么样", ConversationRoutePause, false},
	}
	for _, test := range tests {
		if got := ValidMainConversationEvidenceActionIntent(test.content, test.action); got != test.want {
			t.Errorf("ValidMainConversationEvidenceActionIntent(%q, %q) = %t, want %t", test.content, test.action, got, test.want)
		}
	}
}
