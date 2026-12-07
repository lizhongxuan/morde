package app

import (
	"context"
	"testing"
	"time"

	"morde/server/internal/domain"
	"morde/server/internal/domain/monitor"
	"morde/server/internal/domain/task"
)

type monitorTaskReaderStub struct {
	details TaskDetails
	err     error
	calls   int
	ownerID string
}

func (reader *monitorTaskReaderStub) GetTask(_ context.Context, taskID, ownerID string) (TaskDetails, error) {
	reader.calls++
	reader.ownerID = ownerID
	if reader.err != nil {
		return TaskDetails{}, reader.err
	}
	if taskID != reader.details.Task.ID || ownerID != reader.details.Task.OwnerID {
		return TaskDetails{}, domain.NewError(domain.CodeNotFound, "task is unavailable")
	}
	return reader.details, nil
}

func TestTaskMonitorProbeTaskStateAndRevisionFence(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, time.December, 7, 12, 0, 0, 0, time.UTC)
	details := monitorTaskDetails(task.StatusCompleted)
	reader := &monitorTaskReaderStub{details: details}
	probe, err := NewTaskMonitorProbe(reader)
	if err != nil {
		t.Fatal(err)
	}
	condition := monitor.TaskCondition{TaskID: details.Task.ID, TaskRevision: 4,
		Subject: monitor.TaskSubjectTask, ExpectedTaskState: task.StatusCompleted}

	result, err := probe.Check(ctx, details.Task.OwnerID, condition, now.Add(time.Hour), now)
	if err != nil || result.Outcome != monitor.OutcomeSatisfied || result.Reason != TaskMonitorProbeMatched ||
		result.TaskState != task.StatusCompleted || result.ObservedRevision == nil || *result.ObservedRevision != 4 {
		t.Fatalf("completed Task observation = %#v, err=%v", result, err)
	}

	condition.ExpectedTaskState = task.StatusRunning
	result, err = probe.Check(ctx, details.Task.OwnerID, condition, now.Add(time.Hour), now)
	if err != nil || result.Outcome != monitor.OutcomeUnsatisfied || result.Reason != TaskMonitorProbeStateMismatch {
		t.Fatalf("mismatched Task observation = %#v, err=%v", result, err)
	}

	changed := int64(5)
	reader.details.Task.DesiredRevision = &changed
	result, err = probe.Check(ctx, details.Task.OwnerID, condition, now.Add(time.Hour), now)
	if err != nil || result.Outcome != monitor.OutcomeUncheckable || result.Reason != TaskMonitorProbeRevisionChanged {
		t.Fatalf("changed desired revision observation = %#v, err=%v", result, err)
	}
}

func TestTaskMonitorProbeExpiryAndAuthorizationFailuresAreUncheckable(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, time.December, 7, 12, 0, 0, 0, time.UTC)
	details := monitorTaskDetails(task.StatusRunning)
	condition := monitor.TaskCondition{TaskID: details.Task.ID, TaskRevision: 4,
		Subject: monitor.TaskSubjectTask, ExpectedTaskState: task.StatusCompleted}

	reader := &monitorTaskReaderStub{details: details}
	probe, err := NewTaskMonitorProbe(reader)
	if err != nil {
		t.Fatal(err)
	}
	result, err := probe.Check(ctx, details.Task.OwnerID, condition, now, now)
	if err != nil || result.Outcome != monitor.OutcomeUncheckable || result.Reason != TaskMonitorProbeExpired || reader.calls != 0 {
		t.Fatalf("expired monitor observation = %#v, calls=%d, err=%v", result, reader.calls, err)
	}

	reader.err = domain.NewError(domain.CodeUnauthenticated, "task authorization is unavailable")
	result, err = probe.Check(ctx, details.Task.OwnerID, condition, now.Add(time.Hour), now)
	if err != nil || result.Outcome != monitor.OutcomeUncheckable || result.Reason != TaskMonitorProbeAuthorizationUnavailable {
		t.Fatalf("revoked authorization observation = %#v, err=%v", result, err)
	}

	reader.err = nil
	result, err = probe.Check(ctx, "u7654321", condition, now.Add(time.Hour), now)
	if err != nil || result.Outcome != monitor.OutcomeUncheckable || result.Reason != TaskMonitorProbeTargetUnavailable ||
		reader.ownerID != "u7654321" {
		t.Fatalf("cross-owner observation = %#v, owner passed to reader=%q, err=%v", result, reader.ownerID, err)
	}
}

func TestTaskMonitorProbeAgentUsesRevisionBoundStepNotIdleActivity(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, time.December, 7, 12, 0, 0, 0, time.UTC)
	details := monitorTaskDetails(task.StatusRunning)
	details.Agents = []TaskAgentExecution{{ID: "agent_child_2", Status: "idle", TaskRevision: 4}}
	condition := monitor.TaskCondition{TaskID: details.Task.ID, TaskRevision: 4,
		Subject: monitor.TaskSubjectAgent, AgentSessionID: "agent_child_2", ExpectedAgentState: task.StepSucceeded}
	reader := &monitorTaskReaderStub{details: details}
	probe, err := NewTaskMonitorProbe(reader)
	if err != nil {
		t.Fatal(err)
	}

	result, err := probe.Check(ctx, details.Task.OwnerID, condition, now.Add(time.Hour), now)
	if err != nil || result.Outcome != monitor.OutcomeUncheckable || result.Reason != TaskMonitorProbeStateUnavailable {
		t.Fatalf("idle activity without a terminal step = %#v, err=%v", result, err)
	}

	oldRevision := int64(3)
	currentRevision := int64(4)
	details.Steps = []task.Step{
		{ID: "s0000001", Sequence: 1, AgentSessionID: "agent_child_2", TaskRevision: &oldRevision, Status: task.StepSucceeded},
		{ID: "s0000002", Sequence: 2, AgentSessionID: "agent_child_2", TaskRevision: &currentRevision, Status: task.StepRunning},
		{ID: "s0000003", Sequence: 3, AgentSessionID: "agent_child_2", TaskRevision: &currentRevision, Status: task.StepSucceeded},
	}
	reader.details = details
	result, err = probe.Check(ctx, details.Task.OwnerID, condition, now.Add(time.Hour), now)
	if err != nil || result.Outcome != monitor.OutcomeSatisfied || result.AgentState != task.StepSucceeded {
		t.Fatalf("current revision child Agent observation = %#v, err=%v", result, err)
	}
}

func TestTaskMonitorProbeMapsRootAgentOnlyFromTaskLifecycle(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, time.December, 7, 12, 0, 0, 0, time.UTC)
	details := monitorTaskDetails(task.StatusRunning)
	details.Task.AgentSessionID = "agent_root_1"
	details.Agents = []TaskAgentExecution{{ID: "agent_root_1", Status: "idle", TaskRevision: 4}}
	condition := monitor.TaskCondition{TaskID: details.Task.ID, TaskRevision: 4,
		Subject: monitor.TaskSubjectAgent, AgentSessionID: "agent_root_1", ExpectedAgentState: task.StepSucceeded}
	reader := &monitorTaskReaderStub{details: details}
	probe, err := NewTaskMonitorProbe(reader)
	if err != nil {
		t.Fatal(err)
	}

	result, err := probe.Check(ctx, details.Task.OwnerID, condition, now.Add(time.Hour), now)
	if err != nil || result.Outcome != monitor.OutcomeUnsatisfied || result.AgentState != task.StepRunning {
		t.Fatalf("running root Agent with idle activity = %#v, err=%v", result, err)
	}
	reader.details.Task.Status = task.StatusCompleted
	result, err = probe.Check(ctx, details.Task.OwnerID, condition, now.Add(time.Hour), now)
	if err != nil || result.Outcome != monitor.OutcomeSatisfied || result.AgentState != task.StepSucceeded {
		t.Fatalf("completed root Agent = %#v, err=%v", result, err)
	}
}

func monitorTaskDetails(status task.Status) TaskDetails {
	revision := int64(4)
	return TaskDetails{Task: task.Task{ID: "q1234567", OwnerID: "u1234567", InitiatorID: "u1234567",
		Status: status, CurrentRevision: &revision, DesiredRevision: &revision, AgentSessionID: "agent_root_1"}}
}
