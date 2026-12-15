package app

import (
	"context"
	"errors"
	"time"

	"morde/server/internal/domain"
	"morde/server/internal/domain/monitor"
	"morde/server/internal/domain/task"
)

type TaskMonitorProbeReason string

const (
	TaskMonitorProbeMatched                  TaskMonitorProbeReason = "matched"
	TaskMonitorProbeStateMismatch            TaskMonitorProbeReason = "state_mismatch"
	TaskMonitorProbeExpired                  TaskMonitorProbeReason = "expired"
	TaskMonitorProbeTargetUnavailable        TaskMonitorProbeReason = "target_unavailable"
	TaskMonitorProbeAuthorizationUnavailable TaskMonitorProbeReason = "authorization_unavailable"
	TaskMonitorProbeRevisionChanged          TaskMonitorProbeReason = "revision_changed"
	TaskMonitorProbeStateUnavailable         TaskMonitorProbeReason = "state_unavailable"
)

// TaskMonitorProbeResult contains bounded status evidence only. It deliberately
// excludes Task result text, step summaries, and Agent activity text.
type TaskMonitorProbeResult struct {
	Outcome          monitor.ProbeOutcome
	Reason           TaskMonitorProbeReason
	TaskID           string
	ExpectedRevision int64
	ObservedRevision *int64
	TaskState        task.Status
	AgentState       task.StepStatus
	CheckedAt        time.Time
}

type TaskMonitorProbe struct {
	reader TaskReader
}

func NewTaskMonitorProbe(reader TaskReader) (*TaskMonitorProbe, error) {
	if reader == nil {
		return nil, errors.New("task monitor reader is required")
	}
	return &TaskMonitorProbe{reader: reader}, nil
}

// Check observes the exact Task revision named by a monitor. A time-expired
// monitor is closed before any Task read. Authorization and target failures are
// represented as uncheckable, never as a matching or missing-state result.
func (probe *TaskMonitorProbe) Check(ctx context.Context, ownerID string, condition monitor.TaskCondition,
	expiresAt, now time.Time) (TaskMonitorProbeResult, error) {
	result := TaskMonitorProbeResult{
		Outcome: monitor.OutcomeUncheckable, TaskID: condition.TaskID,
		ExpectedRevision: condition.TaskRevision, CheckedAt: now.UTC(),
	}
	if probe == nil || probe.reader == nil {
		return result, domain.NewError(domain.CodeUnsupported, "task monitor probe is unavailable")
	}
	if !domain.ValidUserID(ownerID) || condition.Validate() != nil || expiresAt.IsZero() || now.IsZero() {
		return result, domain.InvalidArgument("task_monitor", "task monitor probe request is invalid")
	}
	if !now.Before(expiresAt) {
		result.Reason = TaskMonitorProbeExpired
		return result, nil
	}

	details, err := probe.reader.GetTask(ctx, condition.TaskID, ownerID)
	if err != nil {
		switch domain.CodeOf(err) {
		case domain.CodeUnauthenticated, domain.CodeForbidden, domain.CodeAccountDisabled,
			domain.CodeAccountPending, domain.CodeAccountRejected:
			result.Reason = TaskMonitorProbeAuthorizationUnavailable
			return result, nil
		case domain.CodeNotFound:
			result.Reason = TaskMonitorProbeTargetUnavailable
			return result, nil
		default:
			return result, err
		}
	}

	if details.Task.ID != condition.TaskID || details.Task.ID == "" || details.Task.OwnerID != ownerID {
		result.Reason = TaskMonitorProbeTargetUnavailable
		return result, nil
	}
	if details.Task.CurrentRevision == nil || details.Task.DesiredRevision == nil {
		result.Reason = TaskMonitorProbeStateUnavailable
		return result, nil
	}
	currentRevision := *details.Task.CurrentRevision
	result.ObservedRevision = &currentRevision
	if currentRevision != condition.TaskRevision || *details.Task.DesiredRevision != condition.TaskRevision {
		result.Reason = TaskMonitorProbeRevisionChanged
		return result, nil
	}

	switch condition.Subject {
	case monitor.TaskSubjectTask:
		if !validMonitorTaskState(details.Task.Status) {
			result.Reason = TaskMonitorProbeStateUnavailable
			return result, nil
		}
		result.TaskState = details.Task.Status
		if details.Task.Status == condition.ExpectedTaskState {
			result.Outcome, result.Reason = monitor.OutcomeSatisfied, TaskMonitorProbeMatched
		} else {
			result.Outcome, result.Reason = monitor.OutcomeUnsatisfied, TaskMonitorProbeStateMismatch
		}
		return result, nil
	case monitor.TaskSubjectAgent:
		state, found := taskMonitorAgentState(details, condition.AgentSessionID)
		if !found {
			result.Reason = TaskMonitorProbeStateUnavailable
			return result, nil
		}
		result.AgentState = state
		if state == condition.ExpectedAgentState {
			result.Outcome, result.Reason = monitor.OutcomeSatisfied, TaskMonitorProbeMatched
		} else {
			result.Outcome, result.Reason = monitor.OutcomeUnsatisfied, TaskMonitorProbeStateMismatch
		}
		return result, nil
	default:
		return result, domain.InvalidArgument("task_monitor.subject", "task monitor subject is invalid")
	}
}

func validMonitorTaskState(status task.Status) bool {
	switch status {
	case task.StatusQueued, task.StatusRunning, task.StatusWaitingUser, task.StatusPausing,
		task.StatusPaused, task.StatusCancelling, task.StatusCompleted, task.StatusFailed, task.StatusCancelled:
		return true
	default:
		return false
	}
}

// taskMonitorAgentState derives a root Agent's coarse state from its enclosing
// Task, or a child Agent's state from its revision-bound Task step. The
// separate activity projection can say "idle" while work is incomplete; it is
// intentionally not used as completion evidence.
func taskMonitorAgentState(details TaskDetails, sessionID string) (task.StepStatus, bool) {
	if sessionID == details.Task.AgentSessionID && sessionID != "" {
		switch details.Task.Status {
		case task.StatusQueued:
			return task.StepQueued, true
		case task.StatusRunning:
			return task.StepRunning, true
		case task.StatusWaitingUser:
			return task.StepWaitingUser, true
		case task.StatusCompleted:
			return task.StepSucceeded, true
		case task.StatusFailed:
			return task.StepFailed, true
		case task.StatusCancelled:
			return task.StepCancelled, true
		default:
			return "", false
		}
	}

	var latest *task.Step
	for index := range details.Steps {
		step := &details.Steps[index]
		if step.AgentSessionID != sessionID || step.TaskRevision == nil ||
			*step.TaskRevision != *details.Task.CurrentRevision {
			continue
		}
		if latest == nil || step.Sequence > latest.Sequence {
			latest = step
		}
	}
	if latest == nil || !validMonitorAgentState(latest.Status) {
		return "", false
	}
	return latest.Status, true
}

func validMonitorAgentState(status task.StepStatus) bool {
	switch status {
	case task.StepQueued, task.StepRunning, task.StepWaitingUser, task.StepSucceeded,
		task.StepFailed, task.StepCancelled:
		return true
	default:
		return false
	}
}
