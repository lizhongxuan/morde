package worker

import (
	"context"
	"testing"

	"morde/server/internal/app"
	"morde/server/internal/domain/task"
)

func TestSafeConversationRouteDecisionAllowsPauseResumeAndToolEvidence(t *testing.T) {
	value := app.ConversationRouteContext{
		ActorID: "u1234567",
		Content: "请暂停 q1234567",
		Candidates: []app.ConversationRouteCandidate{
			{TaskID: "q1234567", InitiatorID: "u1234567", Objective: "整理发布报告", Status: task.StatusRunning, Revision: 2},
			{TaskID: "q7654321", InitiatorID: "u1234567", Objective: "整理产品测试", Status: task.StatusPaused, Revision: 1},
		},
	}
	pauseDecision := app.ParseMainConversationRouteDecisionForContext(`{"action":"pause","task_id":"q1234567"}`, value)
	if got := safeConversationRouteDecision(value, pauseDecision); got.Action != app.ConversationRoutePause ||
		got.TaskID != "q1234567" || got.ExpectedRevision != 2 {
		t.Fatalf("valid pause decision was rejected: %+v", got)
	}
	if label := conversationRouteActionLabel(pauseDecision); label != "pause" {
		t.Fatalf("pause action label = %q, want pause", label)
	}

	resumeValue := value
	resumeValue.Content = "请继续 q7654321"
	resumeDecision := app.ParseMainConversationRouteDecisionForContext(`{"action":"resume","task_id":"q7654321"}`, resumeValue)
	if got := safeConversationRouteDecision(resumeValue, resumeDecision); got.Action != app.ConversationRouteResume ||
		got.TaskID != "q7654321" || got.ExpectedRevision != 1 {
		t.Fatalf("valid resume decision was rejected: %+v", got)
	}
	if label := conversationRouteActionLabel(resumeDecision); label != "resume" {
		t.Fatalf("resume action label = %q, want resume", label)
	}

	// Forged pause/resume without matching model output or targeting wrong status must clarify.
	for _, forged := range []app.ConversationRouteDecision{
		{Action: app.ConversationRoutePause, TaskID: "q1234567", ExpectedRevision: 2},
		{Action: app.ConversationRoutePause, TaskID: "q7654321", ExpectedRevision: 1, ModelOutput: `{"action":"pause","task_id":"q7654321"}`},
		{Action: app.ConversationRouteResume, TaskID: "q7654321", ExpectedRevision: 1},
		{Action: app.ConversationRouteResume, TaskID: "q1234567", ExpectedRevision: 2, ModelOutput: `{"action":"resume","task_id":"q1234567"}`},
	} {
		if got := safeConversationRouteDecision(value, forged); got.Action != app.ConversationRouteClarify {
			t.Errorf("forged control %+v survived validation: %+v", forged, got)
		}
	}

	// Tool-evidenced controls targeting a Task outside the historical snapshot candidates must pass worker validation.
	evidenceContext := app.ConversationRouteContext{ActorID: "u1234567", Content: "请暂停 q9999999"}
	for _, tc := range []struct {
		output string
		want   app.ConversationRouteAction
	}{
		{`{"action":"pause","task_id":"q9999999","expected_revision":5,"tool_evidence_call_id":"tasks_call_2"}`, app.ConversationRoutePause},
		{`{"action":"resume","task_id":"q9999999","expected_revision":5,"tool_evidence_call_id":"tasks_call_2"}`, app.ConversationRouteResume},
		{`{"action":"stop","task_id":"q9999999","expected_revision":5,"tool_evidence_call_id":"tasks_call_2"}`, app.ConversationRouteStop},
		{`{"action":"update","task_id":"q9999999","expected_revision":5,"tool_evidence_call_id":"tasks_call_2","acknowledge":true}`, app.ConversationRouteUpdate},
		{`{"action":"status","task_id":"q9999999","expected_revision":5,"tool_evidence_call_id":"tasks_call_2"}`, app.ConversationRouteStatus},
	} {
		parsed := app.ParseMainConversationRouteDecisionForContext(tc.output, evidenceContext)
		if got := safeConversationRouteDecision(evidenceContext, parsed); got.Action != tc.want ||
			got.TaskID != "q9999999" || got.ExpectedRevision != 5 || got.ToolEvidenceCallID != "tasks_call_2" {
			t.Errorf("tool-evidenced %s was rejected: %+v", tc.want, got)
		}
	}

	// Mismatched or misused tool evidence must clarify.
	for _, bad := range []app.ConversationRouteDecision{
		{
			Action: app.ConversationRoutePause, TaskID: "q9999999", ExpectedRevision: 6,
			ToolEvidenceCallID: "tasks_call_2",
			ModelOutput:        `{"action":"pause","task_id":"q9999999","expected_revision":5,"tool_evidence_call_id":"tasks_call_2"}`,
		},
		{
			Action: app.ConversationRouteReply, Reply: "ok", ToolEvidenceCallID: "tasks_call_2",
			ModelOutput: `{"action":"reply","reply":"ok"}`,
		},
	} {
		if got := safeConversationRouteDecision(evidenceContext, bad); got.Action != app.ConversationRouteClarify {
			t.Errorf("invalid tool evidence %+v survived validation: %+v", bad, got)
		}
	}
}

func TestConversationRouteWorkerAppliesMainAgentPause(t *testing.T) {
	worker, stub := newRouteWorkerTest(t)
	stub.claim.ExecutionVersion = app.ConversationRouteExecutionVersionMainAgent
	stub.claim.MainAgentToolsEnabled = true
	stub.snapshot.Context = app.ConversationRouteContext{
		ActorID: "u1234567",
		Content: "请暂停 q9999999",
	}
	raw := `{"action":"pause","task_id":"q9999999","expected_revision":3,"tool_evidence_call_id":"tasks_page_2"}`
	stub.decision = app.ParseMainConversationRouteDecisionForContext(raw, stub.snapshot.Context)
	if _, err := worker.RunOnce(context.Background()); err != nil || len(stub.applied) != 1 {
		t.Fatalf("main Agent pause was not applied: applied=%+v err=%v", stub.applied, err)
	}
	if got := stub.applied[0]; got.Action != app.ConversationRoutePause || got.TaskID != "q9999999" ||
		got.ExpectedRevision != 3 || got.ToolEvidenceCallID != "tasks_page_2" {
		t.Fatalf("applied pause decision changed: %+v", got)
	}
}
