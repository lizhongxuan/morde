package app

import (
	"context"
	"errors"
	"strings"
	"testing"

	"morde/server/internal/domain"
)

type conversationTaskHandoffStub struct {
	created int
	last    ConversationTaskHandoffCommand
	err     error
	found   bool
}

func (s *conversationTaskHandoffStub) CreateConversationTaskHandoff(_ context.Context, command ConversationTaskHandoffCommand) (ConversationTaskHandoffResult, error) {
	s.created++
	s.last = command
	return ConversationTaskHandoffResult{TaskID: "q1234567", Status: "waiting"}, s.err
}

func (s *conversationTaskHandoffStub) RecoverConversationTaskHandoff(_ context.Context, command ConversationTaskHandoffCommand) (ConversationTaskHandoffResult, bool, error) {
	s.last = command
	return ConversationTaskHandoffResult{TaskID: "q1234567", Status: "waiting"}, s.found, s.err
}

func TestMainConversationCreateTaskRequiresSnapshotAndCompletionConditions(t *testing.T) {
	store := &conversationTaskHandoffStub{}
	tool, err := NewMainConversationCreateTask(store)
	if err != nil {
		t.Fatal(err)
	}
	call := ModelToolCall{CallID: "create-call-001", Name: MainConversationCreateTaskToolName,
		Arguments: `{"snapshot_id":"cands_0123456789abcdef0123456789abcdef","candidate_call_id":"candidate-call-001","title":"Review","objective":"Check the result","done_when":"A verified result is available"}`}
	result, err := tool.Execute(context.Background(), ConversationRouteClaim{}, call)
	if err != nil || result.Status != AgentToolSucceeded || !strings.Contains(result.Output, `"task_id":"q1234567"`) || store.created != 1 {
		t.Fatalf("create result = %+v, calls=%d, err=%v", result, store.created, err)
	}
	if store.last.SnapshotID == "" || store.last.DoneWhen == "" || store.last.Objective != "Check the result" {
		t.Fatalf("handoff command lost user-visible requirements: %+v", store.last)
	}
	for _, bad := range []string{
		`{"title":"Review","objective":"Check the result","done_when":"done"}`,
		`{"snapshot_id":"cands_0123456789abcdef0123456789abcdef","title":"Review","objective":"Check the result"}`,
		`{"snapshot_id":"cands_0123456789abcdef0123456789abcdef","title":"Review","objective":"Check","done_when":"done","extra":true}`,
	} {
		call.Arguments = bad
		result, err = tool.Execute(context.Background(), ConversationRouteClaim{}, call)
		if err != nil || result.Status != AgentToolFailed || store.created != 1 {
			t.Fatalf("invalid request reached store: result=%+v calls=%d err=%v", result, store.created, err)
		}
	}
}

func TestMainConversationCreateTaskReturnsConflictAndRecoversOriginalResult(t *testing.T) {
	store := &conversationTaskHandoffStub{err: domain.NewError(domain.CodeConflict, "changed")}
	tool, err := NewMainConversationCreateTask(store)
	if err != nil {
		t.Fatal(err)
	}
	call := ModelToolCall{CallID: "create-call-002", Name: MainConversationCreateTaskToolName,
		Arguments: `{"snapshot_id":"cands_0123456789abcdef0123456789abcdef","candidate_call_id":"candidate-call-002","title":"Review","objective":"Check the result","done_when":"done"}`}
	result, err := tool.Execute(context.Background(), ConversationRouteClaim{}, call)
	if err != nil || result.Status != AgentToolFailed || !strings.Contains(result.Output, "changed") {
		t.Fatalf("candidate conflict was not returned to the model: %+v, err=%v", result, err)
	}
	store.err = errors.New("database response unknown")
	if _, err := tool.Execute(context.Background(), ConversationRouteClaim{}, call); err == nil {
		t.Fatal("an unknown commit outcome was reported as a known failure")
	}
	store.err, store.found = nil, true
	recovered, found, err := tool.Recover(context.Background(), ConversationRouteClaim{}, call)
	if err != nil || !found || recovered.Status != AgentToolSucceeded || !strings.Contains(recovered.Output, `"task_id":"q1234567"`) || store.created != 2 {
		t.Fatalf("recover original result = %+v, found=%t, creates=%d, err=%v", recovered, found, store.created, err)
	}
}
