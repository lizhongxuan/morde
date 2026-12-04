package worker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain/task"
)

const workspaceRangeRepeatTestArgs = `{"expected_revision":0,"path":"evidence.txt","start_byte":0,"max_bytes":16}`

type cloudDSHWorkspaceRangeRepeatTestTools struct {
	*cloudDSHTestTools
	confirmed []string
	paused    []string
}

func (t *cloudDSHWorkspaceRangeRepeatTestTools) ConfirmWorkspaceRangeRepeat(_ context.Context, _ task.Task, call app.ModelToolCall,
	_ app.WorkspaceRangeRepeatResult, successes []app.ModelToolCall, _ bool) (bool, error) {
	if len(successes) != 19 {
		return false, fmt.Errorf("repeat admission has %d successful runs; want 19", len(successes))
	}
	t.confirmed = append(t.confirmed, call.CallID)
	return true, nil
}

func (t *cloudDSHWorkspaceRangeRepeatTestTools) PauseWorkspaceRangeRepeat(_ context.Context, _ task.Task, call app.ModelToolCall,
	_ app.WorkspaceRangeRepeatResult, pause app.TaskWorkspaceRangeRepeatPause) (bool, error) {
	if pause.TaskRevision != call.TaskFence.TaskRevision || pause.ThroughSequence != call.TaskFence.ThroughSequence ||
		pause.Fence.AgentSessionID != call.TaskFence.AgentSessionID || len(pause.CheckpointDigest) != sha256.Size {
		return false, errors.New("repeat pause is missing its verified checkpoint identity")
	}
	t.paused = append(t.paused, call.CallID)
	return true, nil
}

func workspaceRangeRepeatTestOutput(content string) string {
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(content)))
	return fmt.Sprintf(`{"workspace_id":"w1234567","revision":0,"source_mode":"immutable_revision","manifest_sha256":"%s","path":"evidence.txt","size_bytes":%d,"file_sha256":"%s","requested_start_byte":0,"start_byte":0,"end_byte_exclusive":%d,"range_sha256":"%s","content":%q}`,
		digest, len(content), digest, len(content), digest, content)
}

func workspaceRangeRepeatTestTool() app.AgentToolDefinition {
	return app.AgentToolDefinition{ModelTool: app.ModelTool{Name: cloudDSHWorkspaceRangeReadTool,
		Description: "Read a fixed immutable Workspace range.", Parameters: json.RawMessage(`{"type":"object","properties":{"expected_revision":{"type":"integer"},"path":{"type":"string"},"start_byte":{"type":"integer"},"max_bytes":{"type":"integer"}},"required":["expected_revision","path","start_byte","max_bytes"],"additionalProperties":false}`)}}
}

func workspaceRangeRepeatTestCall(n int) app.ModelToolCall {
	return app.ModelToolCall{CallID: fmt.Sprintf("range_call_%d", n), Name: cloudDSHWorkspaceRangeReadTool, Arguments: workspaceRangeRepeatTestArgs}
}

func TestCloudDSHWorkspaceRangeRepeatRuntimeAdmission(t *testing.T) {
	usage := app.ModelUsage{Known: true, InputTokens: 4, OutputTokens: 2}
	for _, tc := range []struct {
		name        string
		baseline    bool
		mixed       bool
		denyAgain   bool
		batch       bool
		wantReads   int
		wantModels  int
		wantDenials int
	}{
		{name: "original dispatch path", baseline: true, wantReads: 20, wantModels: 21},
		{name: "twentieth read skipped", wantReads: 19, wantModels: 21, wantDenials: 1},
		{name: "same batch independent tool finishes", mixed: true, wantReads: 20, wantModels: 21, wantDenials: 2},
		{name: "reaches limit within one batch", mixed: true, batch: true, wantReads: 20, wantModels: 20, wantDenials: 2},
		{name: "persistent blocking pauses after mixed batch", mixed: true, denyAgain: true, wantReads: 20, wantModels: 22, wantDenials: 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			executor, _, _, _, models, value := cloudDSHFixture(t)
			value.Budget.ToolCalls = 100
			rangeTool := workspaceRangeRepeatTestTool()
			statusTool := app.AgentToolDefinition{ModelTool: app.ModelTool{Name: "independent_status", Description: "Check independent work.",
				Parameters: json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`)}}
			base := &cloudDSHTestTools{definitions: []app.AgentToolDefinition{rangeTool, statusTool},
				result:  app.AgentToolResult{Status: app.AgentToolSucceeded, Output: workspaceRangeRepeatTestOutput("verified range")},
				results: map[string]app.AgentToolResult{"independent": {Status: app.AgentToolSucceeded, Output: "Independent check passed."}}}
			guard := &cloudDSHWorkspaceRangeRepeatTestTools{cloudDSHTestTools: base}
			if tc.baseline {
				executor.options.Tools = base
			} else {
				executor.options.Tools = guard
			}
			for i := 1; i <= 20; i++ {
				if i == 19 && tc.batch {
					continue
				}
				calls := []app.ModelToolCall{workspaceRangeRepeatTestCall(i)}
				if i == 20 && tc.batch {
					calls = append([]app.ModelToolCall{workspaceRangeRepeatTestCall(19)}, calls...)
				}
				if i == 20 && tc.mixed {
					calls = append(calls, app.ModelToolCall{CallID: "independent", Name: statusTool.Name, Arguments: "{}"}, workspaceRangeRepeatTestCall(21))
				}
				models.responses = append(models.responses, app.ModelResponse{ToolCalls: calls, StopReason: "tool_calls", Usage: usage})
			}
			if tc.denyAgain {
				for i := 22; i <= 23; i++ {
					models.responses = append(models.responses, app.ModelResponse{ToolCalls: []app.ModelToolCall{workspaceRangeRepeatTestCall(i)}, StopReason: "tool_calls", Usage: usage})
				}
			}
			models.responses = append(models.responses, app.ModelResponse{Text: "Combined verified results.", StopReason: "stop", Usage: usage})
			err := executor.ExecuteTask(context.Background(), value)
			if tc.denyAgain {
				if err != nil || len(guard.paused) != 1 || guard.paused[0] != "range_call_23" {
					t.Fatalf("persistent repeats did not park once: pauses=%v error=%v", guard.paused, err)
				}
			} else if !errors.Is(err, ErrCloudDSHCompletionPending) || len(guard.paused) != 0 {
				t.Fatalf("Runtime should reach completion with its usable results: pauses=%v error=%v", guard.paused, err)
			}
			if len(base.calls) != tc.wantReads || len(models.calls) != tc.wantModels || len(guard.confirmed) != tc.wantDenials {
				t.Fatalf("Broker dispatched %d tools, provider received %d models, repeat denials=%v, want %d/%d/%d",
					len(base.calls), len(models.calls), guard.confirmed, tc.wantReads, tc.wantModels, tc.wantDenials)
			}
			if tc.mixed && base.calls[len(base.calls)-1].CallID != "independent" {
				t.Fatalf("independent work was lost: %v", base.calls)
			}
			lastRequest := string(models.calls[len(models.calls)-1].RawRequest)
			if !tc.baseline && !strings.Contains(lastRequest, "Tool failed: "+app.WorkspaceRangeRepeatDenial) {
				t.Fatal("the next model did not get explicit non-execution feedback")
			}
			if tc.mixed && !strings.Contains(lastRequest, "Independent check passed.") {
				t.Fatal("the next model did not see the completed independent call")
			}
			for _, reminder := range []struct {
				calls int
				text  string
			}{{3, "You are repeating the exact same tool call"}, {5, "consecutive_calls: 5"}, {8, "consecutive_calls: 8"}} {
				if !strings.Contains(string(models.calls[reminder.calls].RawRequest), reminder.text) {
					t.Fatalf("DSH reminder at %d identical calls was lost", reminder.calls)
				}
			}
		})
	}
}

func TestCloudDSHWorkspaceRangeRepeatEvidenceRequiresExactVerifiedHistory(t *testing.T) {
	args, _ := app.ParseWorkspaceRangeRepeatArguments(workspaceRangeRepeatTestArgs)
	const session = "range-history"
	for _, tc := range []string{"unchanged", "new user input", "different target", "different result", "unknown result", "unverified restored result", "live directory result"} {
		t.Run(tc, func(t *testing.T) {
			history := newCloudDSHCheckpointHistory(session)
			for i := 1; i <= 20; i++ {
				call := workspaceRangeRepeatTestCall(i)
				history.calls[call.CallID] = &cloudDSHToolCall{name: call.Name, arguments: []byte(call.Arguments),
					assistantSeq: int64(3*i - 1), callSeq: int64(3 * i), resultSeq: int64(3*i + 1), callSeen: true,
					status: app.AgentToolSucceeded, output: workspaceRangeRepeatTestOutput("verified range"),
					resultSeen: true, historical: true, reconciled: true}
			}
			changed := history.calls["range_call_12"]
			switch tc {
			case "new user input":
				history.workspaceRangeUserInputs = []int64{changed.assistantSeq + 2}
			case "different target":
				changed.arguments = bytes.Replace(changed.arguments, []byte("evidence"), []byte("different"), 1)
			case "different result":
				changed.output = workspaceRangeRepeatTestOutput("different")
			case "unknown result":
				changed.status, changed.resultUnknown = app.AgentToolUnknown, true
			case "unverified restored result":
				changed.reconciled = false
			case "live directory result":
				changed.output = strings.Replace(changed.output, "immutable_revision", "live_directory", 1)
			}
			_, successful := history.workspaceRangeRepeatEvidence("range_call_20", args, "q1234567", session)
			if (len(successful) == 19) != (tc == "unchanged") {
				t.Fatalf("unexpected count of verified matching reads %d", len(successful))
			}
		})
	}
}

func TestCloudDSHWorkspaceRangeRepeatRecoveryRebuildsGuardFromOriginalCheckpoint(t *testing.T) {
	executor, supervisor, _, checkpoints, models, value := cloudDSHFixture(t)
	value.Budget.ToolCalls = 100
	base := &cloudDSHTestTools{definitions: []app.AgentToolDefinition{workspaceRangeRepeatTestTool()},
		result: app.AgentToolResult{Status: app.AgentToolSucceeded, Output: workspaceRangeRepeatTestOutput("verified range")}}
	guard := &cloudDSHWorkspaceRangeRepeatTestTools{cloudDSHTestTools: base}
	executor.options.Tools = guard
	usage := app.ModelUsage{Known: true, InputTokens: 4, OutputTokens: 2}
	for i := 1; i <= 21; i++ {
		models.responses = append(models.responses, app.ModelResponse{ToolCalls: []app.ModelToolCall{workspaceRangeRepeatTestCall(i)},
			StopReason: "tool_calls", Usage: usage})
	}
	models.responses = append(models.responses, app.ModelResponse{Text: "Used the recorded range.", StopReason: "stop", Usage: usage})
	var killed bool
	checkpoints.afterSave = func(command app.AgentCheckpointCommand) {
		if !killed && bytes.Contains(command.Payload, []byte(app.WorkspaceRangeRepeatDenial)) {
			killed = supervisor.cmd.Process.Kill() == nil
		}
	}
	if err := executor.ExecuteTask(context.Background(), value); err == nil || !killed ||
		len(models.calls) != 20 || len(base.calls) != 19 || len(guard.confirmed) != 1 {
		t.Fatalf("initial interruption before checkpoint acknowledgment: killed=%v models=%d reads=%d denials=%v err=%v",
			killed, len(models.calls), len(base.calls), guard.confirmed, err)
	}
	fence := supervisor.launch.Fence
	tail := latestAgentCheckpoint(checkpoints.commands, fence.AgentSessionID)
	value.AgentInstanceID, value.AgentGeneration, value.AgentSessionID = fence.AgentInstanceID, fence.AgentGeneration, fence.AgentSessionID
	value.AgentEngineVersion, value.AgentProfileVersion = fence.EngineVersion, fence.ProfileVersion
	value.CheckpointThroughSequence, value.CheckpointDigest = tail.Through, append([]byte(nil), tail.Digest...)
	value.Lease.Version++
	expires := time.Now().Add(time.Minute)
	value.Lease.ExpiresAt = &expires
	checkpoints.afterSave = nil
	cloudDSHExpireTestRuntime(t, executor)
	if err := executor.ExecuteTask(context.Background(), value); err != nil && !errors.Is(err, ErrCloudDSHCompletionPending) {
		t.Fatalf("repeat checkpoint recovery: %v", err)
	}
	if len(base.calls) != 19 || len(base.recoveryCalls) != 19 || len(guard.confirmed) != 3 ||
		guard.confirmed[1] != "range_call_20" || guard.confirmed[2] != "range_call_21" {
		t.Fatalf("repeat recovery dispatched a denied read or forgot its count: new reads=%d recovery reads=%d denials=%v",
			len(base.calls), len(base.recoveryCalls), guard.confirmed)
	}
}

func TestCloudDSHWorkspaceRangeRepeatChildOnlyStopsTheStalledChild(t *testing.T) {
	executor, _, _, _, models, value := cloudDSHFixture(t)
	value.Budget.ToolCalls = 100
	base := &cloudDSHTestTools{definitions: []app.AgentToolDefinition{workspaceRangeRepeatTestTool()},
		result: app.AgentToolResult{Status: app.AgentToolSucceeded, Output: workspaceRangeRepeatTestOutput("verified range")}}
	guard := &cloudDSHWorkspaceRangeRepeatTestTools{cloudDSHTestTools: base}
	children := &cloudDSHTestChildSessions{}
	executor.options.Tools, executor.options.Children = guard, children
	usage := app.ModelUsage{Known: true, InputTokens: 4, OutputTokens: 2}
	models.responses = []app.ModelResponse{{ToolCalls: []app.ModelToolCall{{CallID: "delegate_range", Name: cloudDSHDelegateToolName,
		Arguments: `{"title":"Inspect evidence","objective":"Read the file range.","tool_names":["morde_workspace_read_range"]}`}},
		StopReason: "tool_calls", Usage: usage}}
	for i := 1; i <= 21; i++ {
		models.responses = append(models.responses, app.ModelResponse{ToolCalls: []app.ModelToolCall{workspaceRangeRepeatTestCall(i)},
			StopReason: "tool_calls", Usage: usage})
	}
	models.responses = append(models.responses, app.ModelResponse{Text: "The delegated work paused. The remaining work needs a new range.", StopReason: "stop", Usage: usage})
	if err := executor.ExecuteTask(context.Background(), value); !errors.Is(err, ErrCloudDSHCompletionPending) {
		t.Fatalf("stalled child kept the parent from handling other work: %v", err)
	}
	if len(models.calls) != 23 || len(base.calls) != 19 || len(guard.confirmed) != 2 || len(guard.paused) != 0 ||
		children.settles != 1 || children.settleCommand.Status != task.StepFailed {
		t.Fatalf("delegated repeat model requests=%d reads=%d denials=%v root pauses=%v child settlement=%+v",
			len(models.calls), len(base.calls), guard.confirmed, guard.paused, children.settleCommand)
	}
	if !strings.Contains(string(models.calls[22].RawRequest), cloudDSHWorkspaceRangeRepeatChildStop) {
		t.Fatal("parent did not get the partial child outcome")
	}
}
