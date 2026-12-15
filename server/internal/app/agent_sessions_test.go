package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"testing"

	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
)

type agentChildSessionStoreStub struct {
	request            AgentChildSessionCreate
	settleStatus       task.StepStatus
	settleText         string
	settleThrough      int64
	settleDigest       []byte
	settleTruncated    bool
	settleResultBytes  int64
	settleResultSHA256 []byte
	listActor          string
	cancelActor        string
	cancelKey          string
	cancelCalls        int
	listCalls          int
	calls              int
	getCalls           int
	settleCalls        int
}

type agentChildSessionMessageStoreStub struct {
	AgentChildSessionStore
	value         StoredAgentChildSessionMessage
	created       int
	listed        int
	claimed       int
	settled       int
	settleStatus  AgentChildSessionMessageStatus
	checkpointSeq int64
	checkpointEnd int64
	checkpointSum []byte
}

func copyStoredAgentChildSessionMessage(value StoredAgentChildSessionMessage) StoredAgentChildSessionMessage {
	value.Ciphertext = append([]byte(nil), value.Ciphertext...)
	value.ContentSHA256 = append([]byte(nil), value.ContentSHA256...)
	value.CheckpointDigest = append([]byte(nil), value.CheckpointDigest...)
	return value
}

func (s *agentChildSessionMessageStoreStub) CreateAgentChildSessionMessage(_ context.Context, _ AgentInstanceFence,
	value StoredAgentChildSessionMessage) (StoredAgentChildSessionMessage, bool, error) {
	if s.value.MessageID != "" {
		if s.value.OperationKey != value.OperationKey || s.value.ChildSessionID != value.ChildSessionID ||
			!bytes.Equal(s.value.ContentSHA256, value.ContentSHA256) {
			return StoredAgentChildSessionMessage{}, false, domain.NewError(domain.CodeIdempotencyConflict, "message changed")
		}
		return copyStoredAgentChildSessionMessage(s.value), true, nil
	}
	s.created++
	s.value = copyStoredAgentChildSessionMessage(value)
	return copyStoredAgentChildSessionMessage(s.value), false, nil
}

func (s *agentChildSessionMessageStoreStub) ListAgentChildSessionMessages(context.Context, AgentInstanceFence,
	string) ([]StoredAgentChildSessionMessage, error) {
	s.listed++
	if s.value.Status != AgentChildSessionMessagePending && s.value.Status != AgentChildSessionMessageDelivering {
		return nil, nil
	}
	return []StoredAgentChildSessionMessage{copyStoredAgentChildSessionMessage(s.value)}, nil
}

func (s *agentChildSessionMessageStoreStub) ClaimAgentChildSessionMessage(_ context.Context, _ AgentInstanceFence,
	_, _, _ string) (StoredAgentChildSessionMessage, bool, error) {
	s.claimed++
	if s.value.Status == AgentChildSessionMessagePending {
		s.value.Status = AgentChildSessionMessageDelivering
		s.value.ClaimAgentGeneration = 2
		s.value.ClaimLeaseVersion = 9
		return copyStoredAgentChildSessionMessage(s.value), false, nil
	}
	return copyStoredAgentChildSessionMessage(s.value), true, nil
}

func (s *agentChildSessionMessageStoreStub) SettleAgentChildSessionMessage(_ context.Context, _ AgentInstanceFence,
	_, _, _, _ string, contentDigest []byte, status AgentChildSessionMessageStatus,
	checkpointSequence, checkpointThrough int64, checkpointDigest []byte) (StoredAgentChildSessionMessage, bool, error) {
	s.settled++
	if !bytes.Equal(s.value.ContentSHA256, contentDigest) {
		return StoredAgentChildSessionMessage{}, false, errors.New("digest changed")
	}
	s.settleStatus, s.checkpointSeq, s.checkpointEnd = status, checkpointSequence, checkpointThrough
	s.checkpointSum = append([]byte(nil), checkpointDigest...)
	s.value.Status = status
	s.value.CheckpointSequence, s.value.CheckpointThrough = checkpointSequence, checkpointThrough
	s.value.CheckpointDigest = append([]byte(nil), checkpointDigest...)
	return copyStoredAgentChildSessionMessage(s.value), false, nil
}

func TestAgentChildSessionMessageSealsIdentityAndDeduplicatesOperation(t *testing.T) {
	store := &agentChildSessionMessageStoreStub{}
	service, err := NewAgentChildSessionService(store)
	if err != nil {
		t.Fatal(err)
	}
	sealer, err := NewSealer(bytes.Repeat([]byte{0x4a}, 32))
	if err != nil {
		t.Fatal(err)
	}
	if err := service.SetMessageSealer(sealer); err != nil {
		t.Fatal(err)
	}
	fence := AgentInstanceFence{TaskID: "q1234567", OwnerID: "u1234567", InitiatorID: "u1234567", AgentInstanceID: "agent_1",
		AgentGeneration: 2, AgentSessionID: "session_root", SupervisorID: "supervisor_1", LeaseOwner: "worker_1", LeaseVersion: 9,
		AuthorizationVersion: 3, EngineVersion: "engine", ProfileVersion: "profile"}
	command := AgentChildSessionMessageCommand{Fence: fence, TaskRevision: 12, ConversationID: "c1234567",
		ParentSessionID: fence.AgentSessionID, ChildSessionID: "child_123", CallID: "call_correct_1", Content: "Use the revised source list."}
	first, replayed, err := service.CreateMessage(context.Background(), command)
	if err != nil || replayed || first.Status != AgentChildSessionMessagePending || first.Content != command.Content ||
		first.TaskRevision != command.TaskRevision || first.ParentSessionID != fence.AgentSessionID || first.ChildSessionID != command.ChildSessionID ||
		len(first.ContentSHA256) != sha256.Size || store.created != 1 {
		t.Fatalf("create child message: message=%+v replayed=%t creates=%d err=%v", first, replayed, store.created, err)
	}
	if bytes.Contains(store.value.Ciphertext, []byte(command.Content)) {
		t.Fatal("stored child message exposed plaintext")
	}
	decrypted, err := sealer.openWithAAD(store.value.Ciphertext, agentChildSessionMessageAAD(store.value))
	if err != nil || string(decrypted) != command.Content {
		t.Fatalf("sealed message did not bind/read correctly: content=%q err=%v", decrypted, err)
	}
	wrongScope := copyStoredAgentChildSessionMessage(store.value)
	wrongScope.ChildSessionID = "child_234"
	if _, err := service.openChildMessage(wrongScope); err == nil {
		t.Fatal("ciphertext copied to a sibling child session was accepted")
	}
	second, replayed, err := service.CreateMessage(context.Background(), command)
	if err != nil || !replayed || second.MessageID != first.MessageID || second.Content != first.Content || store.created != 1 {
		t.Fatalf("same child message call did not deduplicate: first=%+v second=%+v replayed=%t err=%v", first, second, replayed, err)
	}
	changed := command
	changed.Content = "Write to another target."
	if _, _, err := service.CreateMessage(context.Background(), changed); err == nil {
		t.Fatal("reusing a call identity with different content was accepted")
	}
	if _, _, err := service.CreateMessage(context.Background(), AgentChildSessionMessageCommand{Fence: fence, TaskRevision: 12,
		ConversationID: "c1234567", ParentSessionID: fence.AgentSessionID, ChildSessionID: "child_123",
		CallID: "call_blank_1", Content: " \n "}); err == nil {
		t.Fatal("blank child message was accepted")
	}
}

func TestAgentChildSessionMessageClaimAndReceiptRequireCheckpointIdentity(t *testing.T) {
	store := &agentChildSessionMessageStoreStub{}
	service, _ := NewAgentChildSessionService(store)
	sealer, _ := NewSealer(bytes.Repeat([]byte{0x5b}, 32))
	if err := service.SetMessageSealer(sealer); err != nil {
		t.Fatal(err)
	}
	fence := AgentInstanceFence{TaskID: "q1234567", OwnerID: "u1234567", InitiatorID: "u1234567", AgentInstanceID: "agent_1",
		AgentGeneration: 2, AgentSessionID: "session_root", SupervisorID: "supervisor_1", LeaseOwner: "worker_1", LeaseVersion: 9,
		AuthorizationVersion: 3, EngineVersion: "engine", ProfileVersion: "profile"}
	message, _, err := service.CreateMessage(context.Background(), AgentChildSessionMessageCommand{Fence: fence, TaskRevision: 12,
		ConversationID: "c1234567", ParentSessionID: fence.AgentSessionID, ChildSessionID: "child_123",
		CallID: "call_correct_2", Content: "Check the target child."})
	if err != nil {
		t.Fatal(err)
	}
	claimed, replayed, err := service.ClaimMessage(context.Background(), fence, fence.AgentSessionID, message.ChildSessionID, message.OperationKey)
	if err != nil || replayed || claimed.Status != AgentChildSessionMessageDelivering || claimed.ClaimAgentGeneration != fence.AgentGeneration {
		t.Fatalf("claim child message: claimed=%+v replayed=%t err=%v", claimed, replayed, err)
	}
	listed, err := service.ListMessages(context.Background(), fence, fence.AgentSessionID)
	if err != nil || len(listed) != 1 || listed[0].MessageID != message.MessageID {
		t.Fatalf("list durable delivery: messages=%+v err=%v", listed, err)
	}
	if _, _, err := service.SettleMessage(context.Background(), AgentChildSessionMessageSettlement{Fence: fence,
		ParentSessionID: fence.AgentSessionID, ChildSessionID: message.ChildSessionID, OperationKey: message.OperationKey,
		MessageID: message.MessageID, ContentSHA256: message.ContentSHA256, Status: AgentChildSessionMessageApplied,
		CheckpointSequence: 4, CheckpointThrough: 8, CheckpointDigest: []byte("short")}); err == nil {
		t.Fatal("invalid checkpoint digest reached the Store")
	}
	digest := sha256.Sum256([]byte("child-checkpoint"))
	applied, replayed, err := service.SettleMessage(context.Background(), AgentChildSessionMessageSettlement{Fence: fence,
		ParentSessionID: fence.AgentSessionID, ChildSessionID: message.ChildSessionID, OperationKey: message.OperationKey,
		MessageID: message.MessageID, ContentSHA256: message.ContentSHA256, Status: AgentChildSessionMessageApplied,
		CheckpointSequence: 4, CheckpointThrough: 8, CheckpointDigest: digest[:]})
	if err != nil || replayed || applied.Status != AgentChildSessionMessageApplied || applied.CheckpointSequence != 4 ||
		applied.CheckpointThrough != 8 || store.settleStatus != AgentChildSessionMessageApplied || !bytes.Equal(store.checkpointSum, digest[:]) {
		t.Fatalf("settle applied child message: result=%+v replayed=%t stored=%+v err=%v", applied, replayed, store.value, err)
	}
}

func (s *agentChildSessionStoreStub) CreateAgentChildSession(_ context.Context, request AgentChildSessionCreate) (AgentChildSession, bool, error) {
	s.request = request
	s.calls++
	return AgentChildSession{TaskID: request.Fence.TaskID, SessionID: request.SessionID, SpawnKey: request.SpawnKey,
		ParentSessionID: request.ParentSessionID, AllowedTools: append([]string(nil), request.AllowedTools...),
		Background: request.Background,
		Step:       task.Step{ID: request.StepID, TaskID: request.Fence.TaskID}}, false, nil
}

func (s *agentChildSessionStoreStub) GetAgentChildSession(_ context.Context, fence AgentInstanceFence, actorSessionID, sessionID string) (AgentChildSession, error) {
	s.getCalls++
	return AgentChildSession{TaskID: fence.TaskID, TaskRevision: 7, SessionID: sessionID, ParentSessionID: actorSessionID, SpawnKey: "call_1"}, nil
}

func (s *agentChildSessionStoreStub) ListAgentChildSessions(_ context.Context, fence AgentInstanceFence, actorSessionID string) ([]AgentChildSession, error) {
	s.listCalls++
	s.listActor = actorSessionID
	return []AgentChildSession{
		{TaskID: fence.TaskID, SessionID: "child_1", ParentSessionID: actorSessionID, SpawnKey: "call_1", Background: true},
		{TaskID: fence.TaskID, SessionID: "child_2", ParentSessionID: actorSessionID, SpawnKey: "call_2", Background: false},
	}, nil
}

func (s *agentChildSessionStoreStub) RequestAgentChildSessionCancel(_ context.Context, fence AgentInstanceFence, actorSessionID, sessionID, operationKey string) (AgentChildSession, bool, error) {
	s.cancelCalls++
	s.cancelActor, s.cancelKey = actorSessionID, operationKey
	return AgentChildSession{TaskID: fence.TaskID, SessionID: sessionID, ParentSessionID: actorSessionID, SpawnKey: "call_1",
		Background: true, CancelRequested: true, Step: task.Step{ID: "step_1", TaskID: fence.TaskID, Status: task.StepRunning}}, s.cancelCalls > 1, nil
}

func (s *agentChildSessionStoreStub) SettleAgentChildSession(_ context.Context, fence AgentInstanceFence, actorSessionID, sessionID string,
	status task.StepStatus, through int64, digest []byte, summary string, truncated bool, resultBytes int64, resultSHA256 []byte) (AgentChildSession, bool, error) {
	s.settleCalls++
	s.settleStatus, s.settleText = status, summary
	s.settleThrough, s.settleDigest = through, append([]byte(nil), digest...)
	s.settleTruncated, s.settleResultBytes, s.settleResultSHA256 = truncated, resultBytes, append([]byte(nil), resultSHA256...)
	return AgentChildSession{TaskID: fence.TaskID, SessionID: sessionID, SpawnKey: "call_1",
		ParentSessionID: actorSessionID, CheckpointThrough: through, CheckpointDigest: append([]byte(nil), digest...),
		ResultBytes: resultBytes, ResultSHA256: append([]byte(nil), resultSHA256...),
		Step: task.Step{ID: "step_1", TaskID: fence.TaskID, Status: status, Summary: summary, SummaryTruncated: truncated}}, false, nil
}

func TestAgentChildSessionServiceHashesArgumentsAndRejectsNonObject(t *testing.T) {
	store := &agentChildSessionStoreStub{}
	service, err := NewAgentChildSessionService(store)
	if err != nil {
		t.Fatal(err)
	}
	command := AgentChildSessionCommand{
		Fence: AgentInstanceFence{TaskID: "q1234567", OwnerID: "u1234567", InitiatorID: "u1234567", AgentInstanceID: "agent_1", AgentGeneration: 1,
			AgentSessionID: "session_root", SupervisorID: "supervisor_1", LeaseOwner: "worker_1", LeaseVersion: 1,
			AuthorizationVersion: 1, EngineVersion: "engine", ProfileVersion: "profile"},
		ParentSessionID: "session_root", SpawnKey: "call_1", Arguments: []byte(`{"instruction":"read"}`),
		Title: " Read file ", Summary: "safe child task", AllowedTools: []string{"file_read", "workspace_search", "morde_consult_readonly_v1"}, Background: true,
	}
	created, replayed, err := service.Create(context.Background(), command)
	if err != nil || replayed || store.calls != 1 {
		t.Fatalf("create child session = %#v replayed=%t calls=%d err=%v", created, replayed, store.calls, err)
	}
	digest := sha256.Sum256(command.Arguments)
	if !bytes.Equal(store.request.RequestHash, digest[:]) || store.request.SessionID != "child_"+store.request.StepID ||
		store.request.Title != "Read file" || store.request.Summary != command.Summary || !store.request.Background ||
		len(store.request.AllowedTools) != 3 || store.request.AllowedTools[0] != "file_read" ||
		store.request.AllowedTools[1] != "morde_consult_readonly_v1" || store.request.AllowedTools[2] != "workspace_search" {
		t.Fatalf("stored child request = %#v", store.request)
	}
	child, err := service.Get(context.Background(), command.Fence, command.Fence.AgentSessionID, "child_1")
	if err != nil || store.getCalls != 1 || child.ParentSessionID != command.Fence.AgentSessionID || child.TaskRevision != 7 {
		t.Fatalf("get child session = %#v calls=%d err=%v", child, store.getCalls, err)
	}
	digest = sha256.Sum256([]byte("checkpoint"))
	resultDigest := sha256.Sum256([]byte("complete result"))
	settled, replayed, err := service.Settle(context.Background(), AgentChildSessionSettleCommand{
		Fence: command.Fence, ActorSessionID: command.Fence.AgentSessionID, SessionID: "child_1",
		Status: task.StepSucceeded, CheckpointThrough: 0, CheckpointDigest: digest[:], Summary: " done ",
		ResultBytes: int64(len("complete result")), ResultSHA256: resultDigest[:],
	})
	if err != nil || replayed || settled.Step.Status != task.StepSucceeded || settled.Step.Summary != "done" ||
		store.settleCalls != 1 || store.settleStatus != task.StepSucceeded || store.settleText != "done" ||
		store.settleThrough != 0 || !bytes.Equal(store.settleDigest, digest[:]) || store.settleResultBytes != int64(len("complete result")) ||
		!bytes.Equal(store.settleResultSHA256, resultDigest[:]) {
		t.Fatalf("settle child session = %#v replayed=%t calls=%d err=%v", settled, replayed, store.settleCalls, err)
	}
	if _, _, err := service.Settle(context.Background(), AgentChildSessionSettleCommand{
		Fence: command.Fence, ActorSessionID: command.Fence.AgentSessionID, SessionID: "child_1", Status: task.StepQueued,
	}); err == nil || store.settleCalls != 1 {
		t.Fatalf("invalid child settlement reached store: calls=%d err=%v", store.settleCalls, err)
	}
	if _, _, err := service.Settle(context.Background(), AgentChildSessionSettleCommand{
		Fence: command.Fence, ActorSessionID: command.Fence.AgentSessionID, SessionID: "child_1",
		Status: task.StepSucceeded, CheckpointThrough: -1,
	}); err == nil || store.settleCalls != 1 {
		t.Fatalf("child succeeded without a committed checkpoint: calls=%d err=%v", store.settleCalls, err)
	}
	command.Arguments = []byte(`null`)
	if _, _, err := service.Create(context.Background(), command); err == nil || store.calls != 1 {
		t.Fatalf("non-object child arguments reached store: calls=%d err=%v", store.calls, err)
	}
}

func TestAgentChildSessionServiceCarriesPlanSelectionAndChildLimit(t *testing.T) {
	store := &agentChildSessionStoreStub{}
	service, err := NewAgentChildSessionService(store)
	if err != nil {
		t.Fatal(err)
	}
	command := AgentChildSessionCommand{
		Fence: AgentInstanceFence{TaskID: "q1234567", OwnerID: "u1234567", InitiatorID: "u1234567", AgentInstanceID: "agent_1", AgentGeneration: 1,
			AgentSessionID: "session_root", SupervisorID: "supervisor_1", LeaseOwner: "worker_1", LeaseVersion: 1,
			AuthorizationVersion: 1, EngineVersion: "engine", ProfileVersion: "profile"},
		ParentSessionID: "session_root", SpawnKey: "call_plan_1", PlanStepID: "collect_sources", PlanRevision: 3,
		Arguments: []byte(`{"objective":"Collect sources"}`), Title: "Collect sources", AllowedTools: []string{"file_read"},
		MaxChildren: 3,
	}
	if _, _, err := service.Create(context.Background(), command); err != nil {
		t.Fatal(err)
	}
	if store.request.PlanStepID != command.PlanStepID || store.request.PlanRevision != command.PlanRevision ||
		store.request.MaxChildren != command.MaxChildren {
		t.Fatalf("plan selector was not carried to Store: %+v", store.request)
	}
	argumentsHash := sha256.Sum256(command.Arguments)
	if bytes.Equal(store.request.RequestHash, argumentsHash[:]) {
		t.Fatal("plan selector was omitted from child request identity")
	}
	firstRequestHash := append([]byte(nil), store.request.RequestHash...)
	command.PlanRevision++
	if _, _, err := service.Create(context.Background(), command); err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(firstRequestHash, store.request.RequestHash) {
		t.Fatal("changing plan revision did not change child request identity")
	}
	for _, invalid := range []struct {
		stepID   string
		revision int64
	}{{stepID: "collect_sources"}, {revision: 3}, {stepID: "bad.step", revision: 3}, {stepID: "collect_sources", revision: 0}} {
		command.PlanStepID, command.PlanRevision = invalid.stepID, invalid.revision
		if _, _, err := service.Create(context.Background(), command); err == nil || store.calls != 2 {
			t.Fatalf("invalid plan selection reached Store: selection=%+v calls=%d err=%v", invalid, store.calls, err)
		}
	}
	command.PlanStepID, command.PlanRevision = "collect_sources", 3
	command.MaxChildren = AgentChildSessionMaxPerParentLimit + 1
	if _, _, err := service.Create(context.Background(), command); err == nil || store.calls != 2 {
		t.Fatalf("out-of-range sibling cap reached Store: calls=%d err=%v", store.calls, err)
	}
}

func TestAgentChildSessionListingAndCancelFenceRoot(t *testing.T) {
	store := &agentChildSessionStoreStub{}
	service, err := NewAgentChildSessionService(store)
	if err != nil {
		t.Fatal(err)
	}
	fence := AgentInstanceFence{TaskID: "q1234567", OwnerID: "u1234567", InitiatorID: "u1234567", AgentInstanceID: "agent_1", AgentGeneration: 1,
		AgentSessionID: "session_root", SupervisorID: "supervisor_1", LeaseOwner: "worker_1", LeaseVersion: 1,
		AuthorizationVersion: 1, EngineVersion: "engine", ProfileVersion: "profile"}
	jobs, err := service.List(context.Background(), fence, fence.AgentSessionID)
	if err != nil || store.listCalls != 1 || len(jobs) != 2 || !jobs[0].Background || jobs[1].Background {
		t.Fatalf("list child sessions = %#v calls=%d err=%v", jobs, store.listCalls, err)
	}
	if _, err := service.List(context.Background(), fence, "child_1"); err != nil || store.listCalls != 2 || store.listActor != "child_1" {
		t.Fatalf("child actor was not forwarded to the authorization store: calls=%d actor=%q err=%v", store.listCalls, store.listActor, err)
	}
	job, replayed, err := service.RequestCancel(context.Background(), AgentChildSessionCancelCommand{
		Fence: fence, ActorSessionID: fence.AgentSessionID, SessionID: "child_1", CallID: "call_cancel_1",
	})
	if err != nil || replayed || !job.Background || !job.CancelRequested || job.Step.Status != task.StepRunning || store.cancelCalls != 1 {
		t.Fatalf("request cancel = %#v replayed=%t calls=%d err=%v", job, replayed, store.cancelCalls, err)
	}
	if store.cancelKey != AgentOperationKey("call_cancel_1") {
		t.Fatalf("root cancellation identity changed: %q", store.cancelKey)
	}
	if _, _, err := service.RequestCancel(context.Background(), AgentChildSessionCancelCommand{
		Fence: fence, ActorSessionID: "child_1", SessionID: "child_2", CallID: "call_cancel_1",
	}); err != nil || store.cancelCalls != 2 || store.cancelActor != "child_1" ||
		store.cancelKey != AgentOperationKey(AgentSessionToolCallID(fence.TaskID, "child_1", "call_cancel_1")) {
		t.Fatalf("child cancellation did not retain the actor-scoped identity: calls=%d actor=%q key=%q err=%v",
			store.cancelCalls, store.cancelActor, store.cancelKey, err)
	}
	if _, _, err := service.RequestCancel(context.Background(), AgentChildSessionCancelCommand{
		Fence: fence, ActorSessionID: "child_1", SessionID: "child_1",
	}); err == nil || store.cancelCalls != 2 {
		t.Fatalf("actor could cancel its own session: calls=%d err=%v", store.cancelCalls, err)
	}
}

func TestAgentSessionToolCallIDIsStableAndScoped(t *testing.T) {
	got := AgentSessionToolCallID("q1234567", "child_1", "call_cancel_1")
	const want = "dsh_03931f3fd4910bb90ae97567a36f5e8131ff763b4640d1017b95bead34ace01c"
	if got != want || got == AgentSessionToolCallID("q1234567", "child_2", "call_cancel_1") ||
		got == AgentSessionToolCallID("q7654321", "child_1", "call_cancel_1") {
		t.Fatalf("child call namespace does not bind task and session: got=%q want=%q", got, want)
	}
}
