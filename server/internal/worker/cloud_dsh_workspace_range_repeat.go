package worker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"sort"

	"morde/server/internal/app"
	"morde/server/internal/domain/task"
)

const cloudDSHWorkspaceRangeReadTool = "morde_workspace_read_range"
const cloudDSHWorkspaceRangeRepeatChildStop = "The delegated work stopped after repeated reads returned the same verified file range. Earlier results were retained. Review the remaining work before choosing the next action."

type cloudDSHWorkspaceRangeRepeatTools interface {
	ConfirmWorkspaceRangeRepeat(context.Context, task.Task, app.ModelToolCall, app.WorkspaceRangeRepeatResult, []app.ModelToolCall, bool) (bool, error)
	PauseWorkspaceRangeRepeat(context.Context, task.Task, app.ModelToolCall, app.WorkspaceRangeRepeatResult, app.TaskWorkspaceRangeRepeatPause) (bool, error)
}

func cloudDSHWorkspaceRangeUserInput(data json.RawMessage) bool {
	var message struct {
		Source struct {
			Kind string `json:"kind"`
		} `json:"source"`
	}
	return json.Unmarshal(cloudDSHUserMessagePayload(data), &message) == nil && message.Source.Kind == "user"
}

func (h *cloudDSHCheckpointHistory) workspaceRangeUserInputBefore(sequence int64) int64 {
	index := sort.Search(len(h.workspaceRangeUserInputs), func(i int) bool { return h.workspaceRangeUserInputs[i] >= sequence })
	if index == 0 {
		return -1
	}
	return h.workspaceRangeUserInputs[index-1]
}

func (h *cloudDSHCheckpointHistory) workspaceRangeRepeatEvidence(callID string, args app.WorkspaceRangeRepeatArguments,
	taskID, rootSessionID string) (app.WorkspaceRangeRepeatResult, []app.ModelToolCall) {
	current := h.calls[callID]
	if current == nil || !current.callSeen {
		return app.WorkspaceRangeRepeatResult{}, nil
	}
	userInput := h.workspaceRangeUserInputBefore(current.assistantSeq)
	type priorCall struct {
		id string
		*cloudDSHToolCall
	}
	var prior []priorCall
	for id, call := range h.calls {
		if call.name == cloudDSHWorkspaceRangeReadTool && call.callSeen &&
			call.callSeq < current.callSeq && call.assistantSeq > userInput {
			prior = append(prior, priorCall{id, call})
		}
	}
	sort.Slice(prior, func(i, j int) bool { return prior[i].callSeq > prior[j].callSeq })
	var proof app.WorkspaceRangeRepeatResult
	var successful []app.ModelToolCall
	for _, call := range prior {
		normalized, ok := app.ParseWorkspaceRangeRepeatArguments(string(call.arguments))
		if !ok || normalized != args {
			// Sibling calls can examine an independent target in the same batch.
			if call.assistantSeq == current.assistantSeq {
				continue
			}
			break
		}
		if call.workspaceRangeRepeatResult != nil {
			continue
		}
		// The Worker owns live results. Restored results need the original,
		// verified checkpoint result and completed Broker reconciliation.
		if call.status != app.AgentToolSucceeded || len(call.runtimeImages) != 0 ||
			(call.historical && (!call.resultSeen || !call.reconciled)) {
			break
		}
		result, ok := args.Result(call.output)
		if !ok || (len(successful) != 0 && proof != result) {
			break
		}
		proof = result
		id := call.id
		if h.sessionID != rootSessionID {
			id = cloudDSHNamespacedToolCallID(taskID, h.sessionID, id)
		}
		successful = append(successful, app.ModelToolCall{CallID: id, Name: call.name, Arguments: string(call.arguments)})
		if len(successful) == app.WorkspaceRangeRepeatMinSuccesses {
			return proof, successful
		}
	}
	return app.WorkspaceRangeRepeatResult{}, nil
}

func (e *CloudDSHExecutor) cloudDSHWorkspaceRangeRepeat(ctx context.Context, value task.Task, state *cloudDSHSessionState,
	callID string, call app.ModelToolCall, recovering bool) (bool, error) {
	if call.Name != cloudDSHWorkspaceRangeReadTool || value.StepRetry != nil {
		return false, nil
	}
	history := state.history
	var recordedDenial bool
	if recovering {
		if recorded := history.recoveryOutput(callID); recorded != nil {
			recordedDenial = *recorded == cloudDSHToolResultText(app.AgentToolFailed, app.WorkspaceRangeRepeatDenial)
			if !recordedDenial {
				// Preserve successful or failed operations from older checkpoints.
				return false, nil
			}
		}
	}
	tools, hasAuthority := e.options.Tools.(cloudDSHWorkspaceRangeRepeatTools)
	args, validArguments := app.ParseWorkspaceRangeRepeatArguments(call.Arguments)
	if hasAuthority && validArguments {
		proof, successful := history.workspaceRangeRepeatEvidence(callID, args, value.ID, call.TaskFence.AgentRootSessionID)
		if len(successful) == app.WorkspaceRangeRepeatMinSuccesses {
			confirmed, err := tools.ConfirmWorkspaceRangeRepeat(ctx, value, call, proof, successful, recordedDenial)
			if err != nil {
				return false, err
			}
			if confirmed {
				history.calls[callID].workspaceRangeRepeatResult = &proof
				return true, nil
			}
		}
	}
	if recordedDenial {
		return false, errors.New("dsh repeated Workspace range denial could not be reconciled")
	}
	return false, nil
}

func (h *cloudDSHCheckpointHistory) workspaceRangeRepeatPauseCall() (string, *cloudDSHToolCall) {
	latest := h.workspaceRangeLatestAssistant
	if latest <= h.workspaceRangeUserInputBefore(h.nextSeq) {
		return "", nil
	}
	previous := int64(-1)
	for _, call := range h.calls {
		if call.assistantSeq < latest && call.assistantSeq > previous {
			previous = call.assistantSeq
		}
	}
	if previous <= h.workspaceRangeUserInputBefore(latest) {
		return "", nil
	}
	var latestID string
	var last, earlier *cloudDSHToolCall
	var args app.WorkspaceRangeRepeatArguments
	var proof app.WorkspaceRangeRepeatResult
	for id, call := range h.calls {
		if call.assistantSeq != latest && call.assistantSeq != previous {
			continue
		}
		if !call.reconciled || call.status != app.AgentToolFailed || call.workspaceRangeRepeatResult == nil {
			// An independent call in either batch gets its own next decision.
			return "", nil
		}
		normalized, ok := app.ParseWorkspaceRangeRepeatArguments(string(call.arguments))
		if !ok || ((earlier != nil || last != nil) && (args != normalized || proof != *call.workspaceRangeRepeatResult)) {
			return "", nil
		}
		args, proof = normalized, *call.workspaceRangeRepeatResult
		if call.assistantSeq == latest && (last == nil || call.callSeq > last.callSeq) {
			latestID, last = id, call
		} else if call.assistantSeq == previous {
			earlier = call
		}
	}
	if last == nil || earlier == nil || earlier.turn != last.turn || earlier.step+1 != last.step {
		return "", nil
	}
	return latestID, last
}

func (e *CloudDSHExecutor) pauseCloudDSHWorkspaceRangeRepeat(ctx context.Context, value task.Task, state *cloudDSHSessionState,
	fence app.AgentInstanceFence, states map[string]*cloudDSHSessionState, input io.WriteCloser) (bool, error) {
	tools, ok := e.options.Tools.(cloudDSHWorkspaceRangeRepeatTools)
	if !ok {
		return false, nil
	}
	root := state.identity.SessionID == fence.AgentSessionID
	for _, child := range states {
		if child != state && !child.settled && (root || child.parentSessionID == state.identity.SessionID) {
			return false, nil
		}
	}
	id, repeat := state.history.workspaceRangeRepeatPauseCall()
	if repeat == nil {
		return false, nil
	}
	if !root {
		// Settle this child through its normal durable failure path. The root
		// and other children remain available to finish their work.
		return true, e.writeCloudDSHChildAbort(ctx, fence, input, state.identity.SessionID, id, cloudDSHWorkspaceRangeRepeatChildStop)
	}
	revision := cloudDSHTaskRevision(value)
	call := app.ModelToolCall{CallID: id, Name: repeat.name, Arguments: string(repeat.arguments),
		TaskFence: cloudDSHModelFencePointer(fence, state.identity.SessionID, state.through, revision)}
	paused, err := tools.PauseWorkspaceRangeRepeat(ctx, value, call, *repeat.workspaceRangeRepeatResult,
		app.TaskWorkspaceRangeRepeatPause{Fence: fence, TaskRevision: revision, ThroughSequence: state.through,
			CheckpointDigest: state.checkpointDigest})
	if err != nil {
		return false, err
	}
	if paused {
		return true, ErrCloudDSHWaitingForUser
	}
	return false, nil
}
