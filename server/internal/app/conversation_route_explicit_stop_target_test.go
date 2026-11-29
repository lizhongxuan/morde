package app

import (
	"encoding/json"
	"strings"
	"testing"

	"morde/server/internal/domain/task"
)

func TestConversationRouteStopCannotOverrideSelectedTask(t *testing.T) {
	const selected, other = "q1234567", "q2345678"
	context := ConversationRouteContext{
		ActorID: "u1234567", ModelID: "p1234567", Content: "停止选中的任务",
		ReferenceTaskID: selected, Candidates: []ConversationRouteCandidate{
			{TaskID: other, InitiatorID: "u1234567", Objective: "另一项任务", Status: task.StatusRunning, Revision: 3},
			{TaskID: selected, InitiatorID: "u1234567", Objective: "已选任务", Status: task.StatusRunning, Revision: 9},
		},
	}
	for _, c := range []struct {
		raw    string
		action ConversationRouteAction
		id     string
	}{
		{`{"action":"stop","task_id":"q2345678"}`, ConversationRouteClarify, ""},
		{`{"action":"stop","task_id":"q1234567"}`, ConversationRouteStop, selected},
	} {
		parsed := ParseConversationRouteDecisionForContext(c.raw, context)
		if parsed.InvalidOutput || parsed.Action != c.action || parsed.TaskID != c.id {
			t.Fatalf("parse %s: got %+v, want action %s and task %s", c.raw, parsed, c.action, c.id)
		}
	}
	wrong := ConversationRouteDecision{Action: ConversationRouteStop, TaskID: other, ExpectedRevision: 3,
		ModelOutput: `{"action":"stop","task_id":"q2345678"}`}
	if ValidConversationRouteStopDecision(context, wrong) {
		t.Fatal("a persisted model choice could override the selected Task")
	}
	request, err := ConversationRouteModelRequest(context)
	if err != nil || !strings.Contains(request.Instructions, "server-supplied reference_task_id") {
		t.Fatalf("selected task instructions missing: %v", err)
	}
	var input struct {
		Reference string                       `json:"reference_task_id"`
		Tasks     []ConversationRouteCandidate `json:"active_tasks"`
	}
	if len(request.Input) != 1 || json.Unmarshal([]byte(request.Input[0].Text), &input) != nil ||
		input.Reference != selected || len(input.Tasks) != 2 || input.Tasks[0].TaskID != selected ||
		context.Candidates[0].TaskID != other {
		t.Fatalf("model target not prioritized without changing source context: %+v", input)
	}
}
