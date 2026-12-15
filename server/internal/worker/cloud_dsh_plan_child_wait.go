package worker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"unicode/utf8"

	"morde/server/internal/app"
	"morde/server/internal/domain/task"
)

type cloudDSHChildWaitPreparer interface {
	PrepareChildTaskWait(context.Context, task.Task, app.ModelToolCall, app.AgentInstanceFence, []byte) (app.TaskPlanStepWait, error)
}

// This package-private capability is currently supplied only by isolated
// tests. Production cannot expose a child wait until source registration,
// wake recovery and safe parking have passed end-to-end acceptance.
type cloudDSHChildWaitTestCapability interface {
	cloudDSHChildWaitTestEnabled() bool
}

type cloudDSHChildWaitService interface {
	LookupPlanChildWait(context.Context, app.TaskPlanStepWaitLookup) (app.TaskPlanStepWaitLookupResult, bool, error)
	RebindPlanChildWait(context.Context, app.TaskPlanChildWaitRebind) (bool, error)
	ActivatePlanChildWait(context.Context, app.TaskPlanStepWaitActivation) (app.TaskPlanStepWait, error)
	CanReleasePlanChildWaits(context.Context, app.TaskPlanStepWaitRelease) (bool, error)
}

type cloudDSHChildWaitPending struct {
	state     *cloudDSHSessionState
	frame     cloudDSHFrame
	request   cloudDSHAgentRequest
	call      app.ModelToolCall
	arguments []byte
	wait      app.TaskPlanStepWait
}

type cloudDSHChildWaitCheckpointResult struct {
	history  *cloudDSHCheckpointHistory
	consumed bool
}

// Returned while a root has background step waits. ExecuteTask must first
// stop the actual Agent, then ask the Store whether all work can be parked.
type cloudDSHPlanStepWaitReleasePending struct {
	release app.TaskPlanStepWaitRelease
}

func (cloudDSHPlanStepWaitReleasePending) Error() string {
	return "dsh plan step waits require a safely stopped Agent"
}

func (cloudDSHPlanStepWaitReleasePending) Unwrap() error {
	return errCloudDSHBackgroundResultPending
}

// No other Agent request may still be in flight when the Worker asks the
// Store to check whether the entire DAG can safely be parked.
func cloudDSHOnlyPendingChildWaitRequests(states map[string]*cloudDSHSessionState,
	waits map[string]cloudDSHChildWaitPending) bool {
	if len(waits) == 0 {
		return false
	}
	expected := make(map[string]map[string]bool)
	for _, pending := range waits {
		if pending.state == nil || pending.state.agentRequests[pending.request.key()] != pending.request {
			return false
		}
		id := pending.state.identity.SessionID
		if expected[id] == nil {
			expected[id] = map[string]bool{}
		}
		expected[id][pending.request.key()] = true
	}
	for id, state := range states {
		if state == nil {
			return false
		}
		for key := range state.agentRequests {
			if !expected[id][key] {
				return false
			}
		}
	}
	return true
}

func containsWorkerToolName(names []string, target string) bool {
	for _, name := range names {
		if name == target {
			return true
		}
	}
	return false
}

// A personal-memory recovery may retain a running child only when its exact
// open call is the persisted, source-authorized step wait. The Store checks
// the old process stop witness, Attempt and original child checkpoint. This
// read does not rebind or execute the child before the memory proof succeeds.
func (e *CloudDSHExecutor) verifyCloudDSHWaitingPersonalChild(ctx context.Context, claimed task.Task,
	fence app.AgentInstanceFence, child app.AgentChildSession, history *cloudDSHCheckpointHistory) error {
	service, ok := e.options.Children.(cloudDSHChildWaitService)
	if !ok || history == nil || history.sessionID != child.SessionID || !child.Background ||
		child.ParentSessionID != fence.AgentSessionID || !containsWorkerToolName(child.AllowedTools, app.CloudDSHTaskWaitToolName) {
		return errors.New("waiting personal child is not a delegated step wait")
	}
	var callID string
	var call *cloudDSHToolCall
	for id, candidate := range history.calls {
		if candidate == nil || !candidate.callSeen || candidate.resultSeen {
			continue
		}
		if call != nil || candidate.name != app.CloudDSHTaskWaitToolName {
			return errors.New("waiting personal child has another unresolved call")
		}
		callID, call = id, candidate
	}
	if call == nil || !cloudDSHID.MatchString(callID) {
		return errors.New("waiting personal child checkpoint has no open wait")
	}
	ledgerID := cloudDSHNamespacedToolCallID(claimed.ID, child.SessionID, callID)
	lookup, found, err := service.LookupPlanChildWait(ctx, app.TaskPlanStepWaitLookup{Fence: fence,
		ChildSessionID: child.SessionID, CallID: ledgerID})
	if err != nil || !found || (lookup.Wait.State != task.WaitStatePrepared && lookup.Wait.State != task.WaitStateActive &&
		lookup.Wait.State != task.WaitStateReady) || claimed.CurrentRevision == nil || lookup.Wait.TaskRevision != *claimed.CurrentRevision ||
		lookup.Wait.TaskID != fence.TaskID || lookup.Wait.OwnerID != fence.OwnerID || lookup.Wait.ChildSessionID != child.SessionID ||
		lookup.Wait.CallID != ledgerID || lookup.Wait.AttemptID == "" || lookup.Wait.PlanRevision < 1 || lookup.Wait.PlanStepID == "" ||
		lookup.Wait.CheckpointThroughSequence != child.CheckpointThrough || !bytes.Equal(lookup.Wait.CheckpointDigest, child.CheckpointDigest) {
		return errors.New("waiting personal child authorization or checkpoint changed")
	}
	digest, err := app.AgentToolCallRequestDigest(app.ModelToolCall{Name: call.name, CallID: ledgerID, Arguments: string(call.arguments)})
	if err != nil || !bytes.Equal(digest[:], lookup.AdmissionDigest) {
		return errors.New("waiting personal child call identity changed")
	}
	return nil
}

const cloudDSHChildWaitWakeOutput = "An authorized external event was received. Re-check the condition using authorized tools before reporting; this event alone does not establish that the condition is satisfied."

func cloudDSHChildWaitWakeOutputFor(event *task.TaskWaitEvent) (string, error) {
	if event == nil || event.EventID == "" {
		return "", errors.New("child wait wake event is unavailable")
	}
	if string(event.SourceKind) == "timer" {
		switch event.EventType {
		case "recheck_due":
			return "The scheduled recheck time arrived. Re-examine the condition using authorized tools; the passage of time does not establish that it is satisfied.", nil
		case "source_changed":
			return "A wake source's authorization or configuration changed. Recheck current access before using it, and tell the parent Agent if the user needs to restore authorization. The condition has not been verified.", nil
		default:
			return "", errors.New("child wait timer event is unsupported")
		}
	}
	if !event.SourceKind.Valid() {
		return "", errors.New("child wait event source is unsupported")
	}
	return cloudDSHChildWaitWakeOutput, nil
}

// The base catalog is broader than the schema actually shown to this parent.
// Only that pinned delegate schema can permit a model to select child waits.
func cloudDSHPinnedDelegateAllowsChildWait(definitions []app.AgentToolDefinition) bool {
	for _, definition := range definitions {
		if definition.Name != cloudDSHDelegateToolName {
			continue
		}
		var schema struct {
			Properties struct {
				ToolNames struct {
					Items struct {
						Enum []string `json:"enum"`
					} `json:"items"`
				} `json:"tool_names"`
			} `json:"properties"`
		}
		if json.Unmarshal(definition.Parameters, &schema) != nil {
			return false
		}
		for _, name := range schema.Properties.ToolNames.Items.Enum {
			if name == app.CloudDSHTaskWaitToolName {
				return true
			}
		}
		return false
	}
	return false
}

func validateCloudDSHChildWaitLookup(fence app.AgentInstanceFence, state *cloudDSHSessionState,
	call app.ModelToolCall, found app.TaskPlanStepWaitLookupResult) error {
	wait := found.Wait
	digest, err := app.AgentToolCallRequestDigest(call)
	if err != nil || call.TaskFence == nil || state == nil || state.history == nil || !state.background ||
		state.parentSessionID != fence.AgentSessionID || state.identity.SessionID == fence.AgentSessionID ||
		wait.TaskID != fence.TaskID || wait.OwnerID != fence.OwnerID || wait.ChildSessionID != state.identity.SessionID ||
		wait.CallID != call.CallID || wait.TaskRevision != call.TaskFence.TaskRevision ||
		wait.CheckpointThroughSequence != state.through || !bytes.Equal(wait.CheckpointDigest, state.checkpointDigest) ||
		!bytes.Equal(found.AdmissionDigest, digest[:]) {
		return errors.New("child wait no longer matches the authorized call and checkpoint")
	}
	return nil
}

// cloudDSHChildWaitWake is produced from a server-authorized ready wait and
// the exact output sent to the original child's open tool call. An event is a
// signal to recheck, not evidence that the requested condition is satisfied.
type cloudDSHChildWaitWake struct {
	wait      app.TaskPlanStepWait
	eventID   string
	callID    string // DSH checkpoint ID; wait.CallID is the namespaced ledger ID.
	arguments []byte
	output    string
}

// verifiedCloudDSHChildWaitConsumption binds a wake receipt to the exact
// tool call and output that were durably checkpointed by this child after the
// original wait checkpoint. A bare event or a model's own assertion cannot
// satisfy this check. Caller invokes it only after checkpoint Save succeeds.
func verifiedCloudDSHChildWaitConsumption(fence app.AgentInstanceFence, state *cloudDSHSessionState,
	wake cloudDSHChildWaitWake) (app.TaskPlanStepWaitConsumption, error) {
	wait := wake.wait
	if state == nil || state.history == nil || state.identity.SessionID != wait.ChildSessionID ||
		state.identity.TaskID != fence.TaskID || state.identity.OwnerID != fence.OwnerID ||
		state.parentSessionID != fence.AgentSessionID || wait.TaskID != fence.TaskID || wait.OwnerID != fence.OwnerID ||
		wait.TaskRevision < 0 || wait.AttemptID == "" || wait.WaitSequence < 1 || wake.callID == "" ||
		wait.CallID != cloudDSHNamespacedToolCallID(fence.TaskID, wait.ChildSessionID, wake.callID) ||
		wake.eventID == "" || state.through <= wait.CheckpointThroughSequence || len(state.checkpointDigest) != sha256.Size ||
		state.history.sessionID != wait.ChildSessionID || state.history.nextSeq != state.through+1 ||
		!utf8.ValidString(wake.output) || len(wake.output) == 0 || len(wake.output) > 64<<10 {
		return app.TaskPlanStepWaitConsumption{}, errors.New("child wait checkpoint identity is invalid")
	}
	call := state.history.calls[wake.callID]
	arguments, valid := canonicalCloudDSHJSON(wake.arguments)
	if call == nil || !valid || call.name != app.CloudDSHTaskWaitToolName || !bytes.Equal(call.arguments, arguments) ||
		!call.callSeen || call.callSeq > wait.CheckpointThroughSequence || !call.resultSeen || !call.reconciled ||
		call.resultUnknown || call.status != app.AgentToolSucceeded || call.output != wake.output ||
		call.resultText != cloudDSHToolResultText(app.AgentToolSucceeded, wake.output) ||
		call.resultSeq <= wait.CheckpointThroughSequence || call.resultSeq > state.through {
		return app.TaskPlanStepWaitConsumption{}, errors.New("child wait wake result is not confirmed in its checkpoint")
	}
	resultDigest := sha256.Sum256([]byte(wake.output))
	return app.TaskPlanStepWaitConsumption{Fence: fence, TaskRevision: wait.TaskRevision, AttemptID: wait.AttemptID,
		WaitSequence: wait.WaitSequence, ChildSessionID: wait.ChildSessionID, EventID: wake.eventID,
		CheckpointThrough: state.through, CheckpointDigest: append([]byte(nil), state.checkpointDigest...),
		ResultDigest: resultDigest[:]}, nil
}

// saveCloudDSHCheckpointWithChildWait checks the candidate DSH history before
// asking the checkpoint service to save it. If the child has checkpointed
// the wake result, its consumption receipt travels in the same transaction;
// earlier checkpoint pages remain ordinary checkpoints and leave the wait open.
func saveCloudDSHCheckpointWithChildWait(ctx context.Context, checkpoints CloudDSHCheckpoints,
	state *cloudDSHSessionState, command app.AgentCheckpointCommand, fence app.AgentInstanceFence,
	wake cloudDSHChildWaitWake) (*cloudDSHCheckpointHistory, bool, error) {
	if state == nil || state.history == nil {
		return nil, false, errors.New("child wait checkpoint history is unavailable")
	}
	candidate := state.history.clone()
	if err := candidate.append(command.Payload, command.From, command.Through); err != nil {
		return nil, false, err
	}
	call := candidate.calls[wake.callID]
	consumed := call != nil && call.resultSeen
	if consumed {
		// The observation loop may update unrelated activity fields while Save
		// runs. Copy only the immutable identity and the candidate history.
		updated := cloudDSHSessionState{identity: state.identity, parentSessionID: state.parentSessionID,
			history: candidate, through: command.Through, checkpointDigest: append([]byte(nil), command.Digest...)}
		receipt, err := verifiedCloudDSHChildWaitConsumption(fence, &updated, wake)
		if err != nil {
			return nil, false, err
		}
		command.PlanChildWait = &receipt
	}
	if _, err := checkpoints.Save(ctx, command); err != nil {
		if consumed && errors.Is(err, app.ErrTaskPlanStepWaitWakeSuperseded) {
			// The candidate checkpoint and stale wake were rolled back together.
			// Stop this runtime and reclaim the original child checkpoint so the
			// next Worker can read the higher-priority authorization-change event.
			return nil, false, errors.Join(errCloudDSHBackgroundResultPending, app.ErrTaskPlanStepWaitWakeSuperseded)
		}
		return nil, false, errors.New("dsh child wait checkpoint was not durably confirmed")
	}
	return candidate, consumed, nil
}
