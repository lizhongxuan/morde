package worker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"testing"

	"morde/server/internal/app"
	"morde/server/internal/domain/task"
)

type personalWaitLookupFixture struct {
	cloudDSHTestChildSessions
	result app.TaskPlanStepWaitLookupResult
	found  bool
	err    error
	lookup app.TaskPlanStepWaitLookup
}

func (s *personalWaitLookupFixture) LookupPlanChildWait(_ context.Context, lookup app.TaskPlanStepWaitLookup) (app.TaskPlanStepWaitLookupResult, bool, error) {
	s.lookup = lookup
	return s.result, s.found, s.err
}

func (*personalWaitLookupFixture) RebindPlanChildWait(context.Context, app.TaskPlanChildWaitRebind) (bool, error) {
	return false, errors.New("unexpected rebind during memory proof")
}

func (*personalWaitLookupFixture) ActivatePlanChildWait(context.Context, app.TaskPlanStepWaitActivation) (app.TaskPlanStepWait, error) {
	return app.TaskPlanStepWait{}, errors.New("unexpected activation during memory proof")
}

func (*personalWaitLookupFixture) CanReleasePlanChildWaits(context.Context, app.TaskPlanStepWaitRelease) (bool, error) {
	return false, errors.New("unexpected release during memory proof")
}

func TestPersonalRecoveryRequiresTheExactCheckpointedChildWait(t *testing.T) {
	const taskID, childID, rootID, callID = "q1234567", "child_1", "root_1", "wait_call"
	const arguments = `{"blocked_requirement_ids":["req"],"wake_event_types":["resource_changed"],"expires_after_seconds":60,"expiry_action":"pause"}`
	revision := int64(2)
	claimed := task.Task{ID: taskID, CurrentRevision: &revision}
	fence := app.AgentInstanceFence{TaskID: taskID, OwnerID: "owner_1", AgentSessionID: rootID}
	checkpointDigest := bytes.Repeat([]byte{0x43}, sha256.Size)
	child := app.AgentChildSession{TaskID: taskID, SessionID: childID, ParentSessionID: rootID, Background: true,
		AllowedTools: []string{app.CloudDSHTaskWaitToolName}, CheckpointThrough: 3, CheckpointDigest: checkpointDigest}
	history := newCloudDSHCheckpointHistory(childID)
	history.calls[callID] = &cloudDSHToolCall{name: app.CloudDSHTaskWaitToolName, arguments: []byte(arguments), callSeen: true}
	ledgerID := cloudDSHNamespacedToolCallID(taskID, childID, callID)
	requestDigest, err := app.AgentToolCallRequestDigest(app.ModelToolCall{Name: app.CloudDSHTaskWaitToolName, CallID: ledgerID, Arguments: arguments})
	if err != nil {
		t.Fatal(err)
	}
	base := app.TaskPlanStepWaitLookupResult{Wait: app.TaskPlanStepWait{TaskID: taskID, OwnerID: fence.OwnerID, ChildSessionID: childID,
		CallID: ledgerID, AttemptID: "attempt_1", PlanRevision: 1, PlanStepID: "step_1",
		TaskRevision: revision, CheckpointThroughSequence: 3, CheckpointDigest: checkpointDigest, State: task.WaitStateActive},
		AdmissionDigest: requestDigest[:]}
	for _, tc := range []struct {
		name   string
		alter  func(*personalWaitLookupFixture, *app.AgentChildSession, *cloudDSHCheckpointHistory)
		accept bool
	}{
		{name: "exact authorized wait", accept: true},
		{name: "authorization withdrawn or old process not stopped", alter: func(s *personalWaitLookupFixture, _ *app.AgentChildSession, _ *cloudDSHCheckpointHistory) {
			s.err = errors.New("authorization or stop witness unavailable")
		}},
		{name: "unknown external effect", alter: func(s *personalWaitLookupFixture, _ *app.AgentChildSession, _ *cloudDSHCheckpointHistory) {
			s.err = errors.New("unreconciled operation")
		}},
		{name: "wait not found", alter: func(s *personalWaitLookupFixture, _ *app.AgentChildSession, _ *cloudDSHCheckpointHistory) {
			s.found = false
		}},
		{name: "different revision", alter: func(s *personalWaitLookupFixture, _ *app.AgentChildSession, _ *cloudDSHCheckpointHistory) {
			s.result.Wait.TaskRevision++
		}},
		{name: "different returned task", alter: func(s *personalWaitLookupFixture, _ *app.AgentChildSession, _ *cloudDSHCheckpointHistory) {
			s.result.Wait.TaskID = "q7654321"
		}},
		{name: "different returned child", alter: func(s *personalWaitLookupFixture, _ *app.AgentChildSession, _ *cloudDSHCheckpointHistory) {
			s.result.Wait.ChildSessionID = "child_2"
		}},
		{name: "different returned call", alter: func(s *personalWaitLookupFixture, _ *app.AgentChildSession, _ *cloudDSHCheckpointHistory) {
			s.result.Wait.CallID = "other_call"
		}},
		{name: "missing attempt", alter: func(s *personalWaitLookupFixture, _ *app.AgentChildSession, _ *cloudDSHCheckpointHistory) {
			s.result.Wait.AttemptID = ""
		}},
		{name: "different checkpoint", alter: func(s *personalWaitLookupFixture, _ *app.AgentChildSession, _ *cloudDSHCheckpointHistory) {
			s.result.Wait.CheckpointDigest = bytes.Repeat([]byte{0x44}, sha256.Size)
		}},
		{name: "different admission", alter: func(s *personalWaitLookupFixture, _ *app.AgentChildSession, _ *cloudDSHCheckpointHistory) {
			s.result.AdmissionDigest = bytes.Repeat([]byte{0x45}, sha256.Size)
		}},
		{name: "already consumed", alter: func(s *personalWaitLookupFixture, _ *app.AgentChildSession, _ *cloudDSHCheckpointHistory) {
			s.result.Wait.State = task.WaitStateConsumed
		}},
		{name: "ordinary background child", alter: func(_ *personalWaitLookupFixture, c *app.AgentChildSession, _ *cloudDSHCheckpointHistory) {
			c.AllowedTools = []string{"some_other_tool"}
		}},
		{name: "different child", alter: func(_ *personalWaitLookupFixture, c *app.AgentChildSession, _ *cloudDSHCheckpointHistory) {
			c.SessionID = "child_2"
		}},
		{name: "other parent", alter: func(_ *personalWaitLookupFixture, c *app.AgentChildSession, _ *cloudDSHCheckpointHistory) {
			c.ParentSessionID = "root_2"
		}},
		{name: "second unresolved operation", alter: func(_ *personalWaitLookupFixture, _ *app.AgentChildSession, h *cloudDSHCheckpointHistory) {
			h.calls["other"] = &cloudDSHToolCall{name: "write", callSeen: true}
		}},
		{name: "wait already has result", alter: func(_ *personalWaitLookupFixture, _ *app.AgentChildSession, h *cloudDSHCheckpointHistory) {
			h.calls[callID].resultSeen = true
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := &personalWaitLookupFixture{result: base, found: true}
			candidate, candidateHistory := child, history.clone()
			if tc.alter != nil {
				tc.alter(fixture, &candidate, candidateHistory)
			}
			executor := &CloudDSHExecutor{options: CloudDSHExecutorOptions{Children: fixture}}
			err := executor.verifyCloudDSHWaitingPersonalChild(context.Background(), claimed, fence, candidate, candidateHistory)
			if (err == nil) != tc.accept {
				t.Fatalf("accepted=%t, expected %t: %v", err == nil, tc.accept, err)
			}
			if tc.accept && (fixture.lookup.ChildSessionID != childID || fixture.lookup.CallID != ledgerID || fixture.lookup.Fence.TaskID != taskID) {
				t.Fatal("lookup was not bound to the original child and call")
			}
		})
	}
}

func TestPersonalRecoveryRejectsWaitingChildWithMemoryMutation(t *testing.T) {
	root := "root_1"
	child := app.AgentChildSession{TaskID: "q1234567", SessionID: "child_1", ParentSessionID: root,
		SpawnKey: "call_1", Background: true, CheckpointThrough: 0, CheckpointDigest: bytes.Repeat([]byte{1}, sha256.Size),
		AllowedTools: []string{"morde_goal_create", app.CloudDSHTaskWaitToolName},
		Step:         task.Step{ID: "step_1", TaskID: "q1234567", Sequence: 1, Kind: "subagent", Status: task.StepRunning}}
	rootHistory := newCloudDSHCheckpointHistory(root)
	_, _, err := (&CloudDSHExecutor{}).cloudDSHRecoverSettledPersonalChildren(context.Background(),
		task.Task{ID: child.TaskID}, app.AgentInstanceFence{TaskID: child.TaskID, AgentSessionID: root},
		0, bytes.Repeat([]byte{2}, sha256.Size), nil, rootHistory, []app.AgentChildSession{child}, true)
	if err == nil || err.Error() != "waiting personal child can modify protected memory" {
		t.Fatalf("waiting child with memory mutation was not rejected: %v", err)
	}
}
