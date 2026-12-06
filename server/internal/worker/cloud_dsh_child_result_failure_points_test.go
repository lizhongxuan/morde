package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain/task"
)

const (
	t14ChildActionCallID = "t14_child_action"
	t14ParentGetCallID   = "t14_get_result"
	t14ChildResult       = `{"version":1,"outcome":"complete","conclusion":"The child result survived recovery.","artifacts":[],"verification_evidence":[],"gaps":[],"truncated":false,"sources_complete":true}`
)

var errT14InjectedInterruption = errors.New("T14 injected interruption")

type t14CountCompleter struct{ calls atomic.Int32 }

func (c *t14CountCompleter) Complete(context.Context, task.Task, app.CloudDSHTaskCompletion) error {
	c.calls.Add(1)
	return nil
}

type t14SettleAfterCommitCrash struct {
	*cloudDSHTestChildSessions
	armed atomic.Bool
	hit   atomic.Bool
}

func (s *t14SettleAfterCommitCrash) Settle(ctx context.Context, command app.AgentChildSessionSettleCommand) (app.AgentChildSession, bool, error) {
	child, replayed, err := s.cloudDSHTestChildSessions.Settle(ctx, command)
	if err == nil && s.armed.CompareAndSwap(true, false) {
		s.hit.Store(true)
		return app.AgentChildSession{}, false, errT14InjectedInterruption
	}
	return child, replayed, err
}

// The fixture has no separate child-to-parent notification port. Its
// pre-delivery fault is before dsh_job_get; its post-delivery fault is after
// the parent checkpoint has committed that result receipt.
func TestCloudDSHChildResultRecoverySurvivesCommitAndNotificationFaults(t *testing.T) {
	executor, supervisor, _, checkpoints, models, value := cloudDSHFixture(t)
	completion := &t14CountCompleter{}
	executor.options.Completion = completion
	revision := int64(0)
	value.CurrentRevision = &revision
	tool := app.AgentToolDefinition{ModelTool: app.ModelTool{Name: "synthetic_write", Description: "Record one synthetic write action.",
		Parameters: json.RawMessage(`{"type":"object","properties":{"value":{"type":"string"}},"required":["value"],"additionalProperties":false}`)}}
	tools := &cloudDSHTestTools{definitions: []app.AgentToolDefinition{tool}, result: app.AgentToolResult{
		Status: app.AgentToolSucceeded, Output: `{"write_id":"synthetic-write-once"}`,
	}}
	baseChildren := &cloudDSHTestChildSessions{}
	children := &t14SettleAfterCommitCrash{cloudDSHTestChildSessions: baseChildren}
	children.armed.Store(true)
	executor.options.Tools, executor.options.Children = tools, children

	childCheckpointCrash := atomic.Bool{}
	parentReceiptCrash := atomic.Bool{}
	beforeParentGetCrash := atomic.Bool{}
	beforeParentGetObserved := atomic.Bool{}
	parentGetCalls := atomic.Int32{}
	spawned := atomic.Bool{}
	childThrough := atomic.Int64{}
	models.complete = func(_ context.Context, call app.ModelCall) (app.ModelResponse, error) {
		if call.Task == nil {
			return app.ModelResponse{}, errors.New("synthetic model call is missing its Task fence")
		}
		if call.Task.AgentSessionID == "child_test" {
			if _, ok := t14ToolResult(call.RawRequest, t14ChildActionCallID); ok {
				return app.ModelResponse{Text: t14ChildResult, StopReason: "stop",
					Usage: app.ModelUsage{Known: true, InputTokens: 4, OutputTokens: 1}}, nil
			}
			return app.ModelResponse{ToolCalls: []app.ModelToolCall{{CallID: t14ChildActionCallID, Name: tool.Name,
				Arguments: `{"value":"write-checkpoint-once"}`}}, StopReason: "tool_calls",
				Usage: app.ModelUsage{Known: true, InputTokens: 3, OutputTokens: 1}}, nil
		}
		if output, ok := t14ToolResult(call.RawRequest, t14ParentGetCallID); ok {
			var result cloudDSHJobResultEnvelope
			if json.Unmarshal([]byte(output), &result) != nil || result.JobID != "child_test" ||
				result.Status != "succeeded" || !result.ResultAvailable || !result.ResultSchemaValid || result.Result == nil ||
				result.Result.Conclusion != "The child result survived recovery." || result.CheckpointThrough != childThrough.Load() {
				return app.ModelResponse{}, errors.New("parent did not receive the committed bounded child result")
			}
			return app.ModelResponse{Text: "Parent reviewed the recovered child result.", StopReason: "stop",
				Usage: app.ModelUsage{Known: true, InputTokens: 5, OutputTokens: 1}}, nil
		}
		if t14ContainsText(call.RawRequest, "Internal continuation:") {
			if beforeParentGetCrash.CompareAndSwap(true, false) {
				beforeParentGetObserved.Store(true)
				return app.ModelResponse{}, errT14InjectedInterruption
			}
			parentGetCalls.Add(1)
			return app.ModelResponse{ToolCalls: []app.ModelToolCall{{CallID: t14ParentGetCallID, Name: cloudDSHJobGetToolName,
				Arguments: `{"job_id":"child_test"}`}}, StopReason: "tool_calls",
				Usage: app.ModelUsage{Known: true, InputTokens: 4, OutputTokens: 1}}, nil
		}
		if spawned.CompareAndSwap(false, true) {
			return app.ModelResponse{ToolCalls: []app.ModelToolCall{{CallID: "t14_spawn", Name: cloudDSHDelegateToolName,
				Arguments: `{"title":"Recover child result","objective":"Record one controlled action and return a compact result.","tool_names":["synthetic_write"],"run_in_background":true}`}},
				StopReason: "tool_calls", Usage: app.ModelUsage{Known: true, InputTokens: 4, OutputTokens: 1}}, nil
		}
		return app.ModelResponse{Text: "I am waiting for the background result.", StopReason: "stop",
			Usage: app.ModelUsage{Known: true, InputTokens: 4, OutputTokens: 1}}, nil
	}

	checkpoints.afterSave = func(command app.AgentCheckpointCommand) {
		sessionID := command.Fence.AgentSessionID
		if sessionID == "child_test" {
			childThrough.Store(command.Through)
			baseChildren.child.CheckpointThrough = command.Through
			baseChildren.child.CheckpointDigest = append([]byte(nil), command.Digest...)
			if !childCheckpointCrash.Load() {
				history, err := t14CheckpointHistory(checkpoints.commands, sessionID)
				if err == nil && history.hasCompletedResult() && childCheckpointCrash.CompareAndSwap(false, true) {
					t14KillRuntime(supervisor)
				}
			}
			return
		}
		history, err := t14CheckpointHistory(checkpoints.commands, sessionID)
		if err == nil {
			if receipt := history.calls[t14ParentGetCallID]; receipt != nil && receipt.callSeen && receipt.resultSeen &&
				parentReceiptCrash.CompareAndSwap(false, true) {
				t14KillRuntime(supervisor)
			}
		}
	}

	if err := executor.ExecuteTask(context.Background(), value); err == nil {
		t.Fatal("child checkpoint interruption did not stop the first attempt")
	}
	if !childCheckpointCrash.Load() || baseChildren.child.Step.Status != task.StepRunning || len(tools.calls) != 1 {
		t.Fatalf("post-checkpoint interruption = checkpoint_crash:%t child:%#v actions:%d",
			childCheckpointCrash.Load(), baseChildren.child, len(tools.calls))
	}

	value = t14NextAttempt(t, executor, supervisor, checkpoints, value, baseChildren)
	if err := executor.ExecuteTask(context.Background(), value); err == nil {
		t.Fatal("lost settlement acknowledgement did not interrupt the second attempt")
	}
	if !children.hit.Load() || baseChildren.child.Step.Status != task.StepSucceeded || baseChildren.settles != 1 || len(tools.calls) != 1 {
		t.Fatalf("post-result-save interruption = hit:%t child:%#v settlements:%d actions:%d",
			children.hit.Load(), baseChildren.child, baseChildren.settles, len(tools.calls))
	}
	settledCheckpoint := latestAgentCheckpoint(checkpoints.commands, baseChildren.child.SessionID)

	value = t14NextAttempt(t, executor, supervisor, checkpoints, value, baseChildren)
	beforeParentGetCrash.Store(true)
	_ = executor.ExecuteTask(context.Background(), value)
	if !beforeParentGetObserved.Load() || parentGetCalls.Load() != 0 {
		t.Fatalf("pre-consumption interruption did not leave a retryable result: observed:%t get_calls:%d",
			beforeParentGetObserved.Load(), parentGetCalls.Load())
	}
	rootSessionID := supervisor.launch.Fence.AgentSessionID
	rootTail := latestAgentCheckpoint(checkpoints.commands, rootSessionID)
	rootHistory, err := t14CheckpointHistory(checkpoints.commands, rootSessionID)
	if err != nil || rootHistory.calls[t14ParentGetCallID] != nil || rootTail.Fence.AgentSessionID == "" {
		t.Fatalf("result was consumed before dsh_job_get: receipt=%#v tail=%#v err=%v",
			rootHistory.calls[t14ParentGetCallID], rootTail, err)
	}

	value = t14NextAttempt(t, executor, supervisor, checkpoints, value, baseChildren)
	if err := executor.ExecuteTask(context.Background(), value); err == nil {
		t.Fatal("post-parent-receipt interruption did not stop the fourth attempt")
	}
	if !parentReceiptCrash.Load() || parentGetCalls.Load() != 1 {
		t.Fatalf("parent receipt checkpoint fault = crash:%t get_calls:%d", parentReceiptCrash.Load(), parentGetCalls.Load())
	}
	value = t14NextAttempt(t, executor, supervisor, checkpoints, value, baseChildren)
	if err := executor.ExecuteTask(context.Background(), value); err != nil {
		t.Fatalf("parent replay after committed result receipt = %v", err)
	}
	if parentGetCalls.Load() != 1 || baseChildren.settles != 1 || len(tools.calls) != 1 || completion.calls.Load() != 1 ||
		tools.calls[0].Name != "synthetic_write" || tools.calls[0].Arguments != `{"value":"write-checkpoint-once"}` ||
		baseChildren.child.Step.Status != task.StepSucceeded || baseChildren.child.CheckpointThrough != settledCheckpoint.Through ||
		!bytes.Equal(baseChildren.child.CheckpointDigest, settledCheckpoint.Digest) {
		t.Fatalf("replay duplicated work or changed the settled child: get_calls:%d settlements:%d actions:%d completions:%d child:%#v checkpoint:%#v",
			parentGetCalls.Load(), baseChildren.settles, len(tools.calls), completion.calls.Load(), baseChildren.child, settledCheckpoint)
	}
	rootSessionID = supervisor.launch.Fence.AgentSessionID
	rootHistory, err = t14CheckpointHistory(checkpoints.commands, rootSessionID)
	if err != nil {
		t.Fatal(err)
	}
	getCall := rootHistory.calls[t14ParentGetCallID]
	if getCall == nil || !getCall.resultSeen ||
		cloudDSHBackgroundResultReceipt(rootHistory, baseChildren.child, value.ID, rootSessionID, value.CurrentRevision) != cloudDSHBackgroundResultReceiptConsumed {
		t.Fatalf("committed parent checkpoint is missing its child-result consumption receipt: %#v", getCall)
	}
	continuations, waiting, err := cloudDSHBackgroundResultContinuations(rootHistory, []app.AgentChildSession{baseChildren.child},
		value.ID, rootSessionID, value.CurrentRevision, []app.AgentToolDefinition{tool})
	if err != nil || waiting || len(continuations) != 0 {
		t.Fatalf("committed result was re-notified after replay: continuations=%#v waiting=%t err=%v", continuations, waiting, err)
	}
}

func TestCloudDSHChildResultFailureReceiptDoesNotConsumeAnOldRevision(t *testing.T) {
	child, history, revision := cloudDSHBackgroundReceiptFixture(t, "child_t14_stale", "session_t14_parent", task.StepSucceeded, false, "complete")
	addCloudDSHJobGetReceipt(t, history, "get_t14_stale", child, true)
	newRevision := revision + 1
	if state := cloudDSHBackgroundResultReceipt(history, child, child.TaskID, history.sessionID, &newRevision); state != cloudDSHBackgroundResultReceiptMissing {
		t.Fatalf("old-revision result receipt state = %q", state)
	}
	continuations, waiting, err := cloudDSHBackgroundResultContinuations(history, []app.AgentChildSession{child},
		child.TaskID, history.sessionID, &newRevision, []app.AgentToolDefinition{cloudDSHReadTool()})
	if err != nil || waiting || len(continuations) != 1 || continuations[0].JobID != child.SessionID {
		t.Fatalf("old-revision result suppressed the current-revision continuation: %#v waiting=%t err=%v", continuations, waiting, err)
	}
}

func t14CheckpointHistory(commands []app.AgentCheckpointCommand, sessionID string) (*cloudDSHCheckpointHistory, error) {
	history := newCloudDSHCheckpointHistory(sessionID)
	history.beginRestore()
	for _, command := range commands {
		if command.Fence.AgentSessionID != sessionID {
			continue
		}
		if err := history.append(command.Payload, command.From, command.Through); err != nil {
			return nil, err
		}
	}
	return history, nil
}

func t14ToolResult(raw json.RawMessage, callID string) (string, bool) {
	var request struct {
		Messages []struct {
			Role       string `json:"role"`
			ToolCallID string `json:"toolCallId"`
			Content    []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"messages"`
	}
	if json.Unmarshal(raw, &request) != nil {
		return "", false
	}
	for _, message := range request.Messages {
		if message.Role == "tool" && message.ToolCallID == callID && len(message.Content) == 1 {
			return message.Content[0].Text, true
		}
	}
	return "", false
}

func t14ContainsText(raw json.RawMessage, fragment string) bool {
	var request struct {
		Messages []struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"messages"`
	}
	if json.Unmarshal(raw, &request) != nil {
		return false
	}
	for _, message := range request.Messages {
		for _, block := range message.Content {
			if strings.Contains(block.Text, fragment) {
				return true
			}
		}
	}
	return false
}

func t14KillRuntime(supervisor *cloudDSHTestSupervisor) {
	supervisor.mu.Lock()
	command := supervisor.cmd
	supervisor.mu.Unlock()
	if command != nil && command.Process != nil {
		_ = command.Process.Kill()
	}
}

func t14NextAttempt(t *testing.T, executor *CloudDSHExecutor, supervisor *cloudDSHTestSupervisor,
	checkpoints *cloudDSHTestCheckpoints, value task.Task, children *cloudDSHTestChildSessions) task.Task {
	t.Helper()
	cloudDSHExpireTestRuntime(t, executor)
	fence := supervisor.launch.Fence
	root := latestAgentCheckpoint(checkpoints.commands, fence.AgentSessionID)
	child := latestAgentCheckpoint(checkpoints.commands, children.child.SessionID)
	if root.Fence.AgentSessionID == "" || child.Fence.AgentSessionID == "" {
		t.Fatalf("recovery checkpoint missing: root=%#v child=%#v", root, child)
	}
	children.child.CheckpointThrough = child.Through
	children.child.CheckpointDigest = append([]byte(nil), child.Digest...)
	value.AgentInstanceID, value.AgentGeneration, value.AgentSessionID = fence.AgentInstanceID, fence.AgentGeneration, fence.AgentSessionID
	value.AgentEngineVersion, value.AgentProfileVersion = fence.EngineVersion, fence.ProfileVersion
	value.CheckpointThroughSequence, value.CheckpointDigest = root.Through, append([]byte(nil), root.Digest...)
	value.Lease.Version++
	expires := time.Now().Add(time.Minute)
	value.Lease.ExpiresAt = &expires
	return value
}
