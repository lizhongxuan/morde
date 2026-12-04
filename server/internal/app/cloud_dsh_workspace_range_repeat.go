package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
	"morde/server/internal/domain/workspace"
)

const WorkspaceRangeRepeatMinSuccesses = 19
const WorkspaceRangeRepeatDenial = "Not executed: this file range has already returned the same verified bytes from the same Workspace version 19 times. Use the existing result, change the requested range or method, or explain what remains."
const WorkspaceRangeRepeatPauseReason = "workspace_range_repeat"

var ErrWorkspaceRangeRepeatWorkPending = errors.New("independent Task work is pending")

type WorkspaceRangeRepeatArguments struct {
	read         cloudDSHWorkspaceReadRangeArguments
	planStepID   string
	planRevision int64
}

func ParseWorkspaceRangeRepeatArguments(raw string) (WorkspaceRangeRepeatArguments, bool) {
	metadata, err := extractCloudDSHPlanStepArguments(raw)
	if err != nil {
		return WorkspaceRangeRepeatArguments{}, false
	}
	read, err := parseCloudDSHWorkspaceRangeArguments(metadata.BusinessArgs)
	if err != nil || validateCloudDSHWorkspacePath(read.Path) != nil || cloudDSHWorkspacePathIsSensitive(read.Path) {
		return WorkspaceRangeRepeatArguments{}, false
	}
	return WorkspaceRangeRepeatArguments{read: read, planStepID: metadata.StepID, planRevision: metadata.PlanRevision}, true
}

type WorkspaceRangeRepeatResult struct {
	workspaceID    string
	revision       int64
	manifestSHA256 string
	fileSHA256     string
	rangeSHA256    string
	size           int64
	start          int64
	end            int64
}

// An identity represents the original result of a successful Broker read.
// Callers must independently verify the result's provenance.
func (a WorkspaceRangeRepeatArguments) Result(output string) (WorkspaceRangeRepeatResult, bool) {
	var result cloudDSHWorkspaceReadRangeOutput
	raw := []byte(output)
	var requiredFields map[string]json.RawMessage
	if !validAgentJSONObject(raw, maxAgentToolOutputBytes) || json.Unmarshal(raw, &requiredFields) != nil || len(requiredFields) != 12 ||
		decodeStrictRuntimeResult(raw, &result) != nil ||
		result.SourceMode != cloudDSHWorkspaceSourceModeImmutableRevision ||
		!domain.ValidWorkspaceID(result.WorkspaceID) || result.Revision < 0 ||
		a.read.ExpectedRevision >= 0 && result.Revision != a.read.ExpectedRevision ||
		result.Path != a.read.Path || result.RequestedStart != a.read.StartByte ||
		result.StartByte < result.RequestedStart || result.EndByteExclusive < result.StartByte ||
		result.EndByteExclusive > result.SizeBytes || result.SizeBytes > cloudDSHWorkspaceReadRangeMaxFileBytes ||
		result.EndByteExclusive-result.StartByte != int64(len(result.Content)) || len(result.Content) > a.read.MaxBytes ||
		!validSyncDigest(result.ManifestSHA256) || !validSyncDigest(result.FileSHA256) ||
		a.read.ExpectedFileSHA256 != "" && a.read.ExpectedFileSHA256 != result.FileSHA256 ||
		result.RangeSHA256 != sha256Hex([]byte(result.Content)) {
		return WorkspaceRangeRepeatResult{}, false
	}
	for _, field := range requiredFields {
		if string(field) == "null" {
			return WorkspaceRangeRepeatResult{}, false
		}
	}
	return WorkspaceRangeRepeatResult{workspaceID: result.WorkspaceID, revision: result.Revision, manifestSHA256: result.ManifestSHA256,
		fileSHA256: result.FileSHA256, rangeSHA256: result.RangeSHA256, size: result.SizeBytes,
		start: result.StartByte, end: result.EndByteExclusive}, true
}

// ConfirmWorkspaceRangeRepeat rechecks read permission and the immutable
// target and records a no-dispatch step. Recovery can rebind the exact step
// without writing a new step or opening a Workspace block.
func (b *CloudDSHToolBroker) ConfirmWorkspaceRangeRepeat(ctx context.Context, claimed task.Task, call ModelToolCall,
	proof WorkspaceRangeRepeatResult, successful []ModelToolCall, recordedDenial bool) (bool, error) {
	args, ok := ParseWorkspaceRangeRepeatArguments(call.Arguments)
	if !ok || len(successful) != WorkspaceRangeRepeatMinSuccesses {
		return false, nil
	}
	details, err := b.currentWorkspaceRangeRepeatTask(ctx, claimed, call)
	if err != nil {
		return false, err
	}
	digest, err := AgentToolCallRequestDigest(call)
	if err != nil {
		return false, err
	}
	step, settled := workspaceRangeToolStep(details, call)
	if recordedDenial && !settled {
		return false, nil
	}
	revision := call.TaskFence.TaskRevision
	if settled {
		if step.Status != task.StepFailed || step.Phase != WorkspaceRangeRepeatPauseReason ||
			step.TaskRevision == nil || *step.TaskRevision > revision || !bytes.Equal(step.RequestDigest, digest[:]) ||
			(*step.TaskRevision != revision && !recordedDenial) {
			return false, nil
		}
		revision = *step.TaskRevision
	}
	if !workspaceRangeRepeatStepsMatch(details, call, args, successful, revision) {
		return false, nil
	}
	replaying := settled && recordedDenial
	if matches, err := b.confirmWorkspaceRangeRepeatTarget(ctx, details, args, proof, replaying); err != nil || !matches {
		return false, err
	}
	if settled {
		return true, nil
	}
	current := details.Task
	step, err = newAgentStep(current.ID, maxStepSequence(details.Steps)+1, "tool", task.StepFailed,
		"跳过重复的文件读取", "同一工作区版本的文件区间已核对，本次读取未执行。")
	if err != nil {
		return false, err
	}
	ctx = withCloudDSHToolActivity(ctx, current, call, b.stepDetailSealer)
	if _, ok := cloudDSHToolActivityFromContext(ctx); !ok {
		return false, domain.NewError(domain.CodeInvalidState, "Workspace range repeat call is not bound to this Task")
	}
	ctx = withTaskToolResultEvidence(ctx, WorkspaceRangeRepeatPauseReason, "")
	err = b.commitProgress(ctx, current, step, current.Usage, task.StatusRunning, "", "task.step", map[string]any{
		"tool": call.Name, "phase": WorkspaceRangeRepeatPauseReason,
	})
	return err == nil, err
}

func (b *CloudDSHToolBroker) currentWorkspaceRangeRepeatTask(ctx context.Context, claimed task.Task, call ModelToolCall) (TaskDetails, error) {
	details, err := b.currentServerTask(ctx, claimed)
	if err != nil {
		return TaskDetails{}, err
	}
	current, fence := details.Task, call.TaskFence
	if fence == nil {
		return TaskDetails{}, domain.NewError(domain.CodeForbidden, "Workspace range repeat authorization is unavailable")
	}
	rootSessionID := fence.AgentRootSessionID
	if rootSessionID == "" {
		rootSessionID = fence.AgentSessionID
	}
	if b.workspaceTools == nil || !cloudDSHWorkspaceToolsEligible(current) ||
		!sameCloudDSHAuthorization(current.Authorization, claimed.Authorization) ||
		call.Name != cloudDSHWorkspaceRangeToolName ||
		current.CurrentRevision == nil || current.DesiredRevision == nil || fence.TaskRevision != *current.CurrentRevision ||
		fence.TaskRevision != *current.DesiredRevision || fence.TaskID != current.ID || fence.InitiatorID != current.InitiatorID ||
		fence.OwnerID != current.OwnerID || fence.AgentInstanceID != current.AgentInstanceID ||
		fence.AgentGeneration != current.AgentGeneration || fence.AuthorizationVersion != current.Authorization.Version ||
		fence.LeaseOwner != current.Lease.Owner || fence.LeaseVersion != current.Lease.Version ||
		rootSessionID != current.AgentSessionID || fence.AgentSessionID == "" {
		return TaskDetails{}, domain.NewError(domain.CodeForbidden, "Workspace range repeat authorization is unavailable")
	}
	if err := b.authorizeWorkspaceRangeRead(ctx, current); err != nil {
		return TaskDetails{}, err
	}
	return details, nil
}

func workspaceRangeToolStep(details TaskDetails, call ModelToolCall) (task.Step, bool) {
	for _, step := range details.Steps {
		if step.AgentSessionID == call.TaskFence.AgentSessionID && step.ToolCallKey == call.CallID && step.ToolName == call.Name {
			return step, true
		}
	}
	return task.Step{}, false
}

func workspaceRangeRepeatStepsMatch(details TaskDetails, call ModelToolCall, args WorkspaceRangeRepeatArguments,
	successful []ModelToolCall, revision int64) bool {
	steps := make(map[string]task.Step, len(successful))
	for _, step := range details.Steps {
		if step.Status == task.StepSucceeded && step.AgentSessionID == call.TaskFence.AgentSessionID &&
			step.TaskRevision != nil && *step.TaskRevision == revision && step.ToolName == call.Name {
			steps[step.ToolCallKey] = step
		}
	}
	for _, prior := range successful {
		normalized, ok := ParseWorkspaceRangeRepeatArguments(prior.Arguments)
		digest, err := AgentToolCallRequestDigest(prior)
		if !ok || normalized != args || prior.Name != call.Name || prior.CallID == call.CallID || err != nil ||
			!bytes.Equal(steps[prior.CallID].RequestDigest, digest[:]) {
			return false
		}
		delete(steps, prior.CallID)
	}
	return true
}

func (b *CloudDSHToolBroker) confirmWorkspaceRangeRepeatTarget(ctx context.Context, details TaskDetails,
	args WorkspaceRangeRepeatArguments, proof WorkspaceRangeRepeatResult, replaying bool) (bool, error) {
	current := details.Task
	if cloudDSHGoalFollowupReadOnlyTask(current) && !goalFollowupReadOnlyToolAllowed(cloudDSHWorkspaceRangeToolName) {
		return false, nil
	}
	if replaying {
		// A saved denial refers to the original target, even if a later
		// Workspace checkpoint or plan was advanced before recovery.
		args.read.ExpectedRevision = proof.revision
	} else {
		metadata := cloudDSHPlanStepArguments{StepID: args.planStepID, PlanRevision: args.planRevision, HasStepID: args.planStepID != ""}
		if _, err := validateCloudDSHPlanStepSelection(details, metadata, "direct read"); err != nil {
			return false, nil
		}
	}
	revision, err := cloudDSHWorkspaceReadRevision(current, args.read.ExpectedRevision)
	if err != nil || proof.workspaceID != current.WorkspaceID || proof.revision != revision {
		return false, nil
	}
	t := b.workspaceTools
	matches := false
	check := func(operationCtx context.Context) error {
		live, err := t.workspaces.UsesLiveDirectorySource(operationCtx, taskWorkspaceOwner(current), current.WorkspaceID)
		if err != nil || live {
			return err
		}
		snapshot, err := t.readSnapshot(operationCtx, current, revision)
		if err != nil {
			// The ordinary read owns errors for missing and out-of-date targets.
			return nil
		}
		if snapshot.manifestSHA256 != proof.manifestSHA256 ||
			revision == *current.InputRevision && snapshot.manifestSHA256 != hex.EncodeToString(current.ContextDigest) ||
			workspacePathHasSymlinkAncestor(snapshot.files, args.read.Path, true) {
			return nil
		}
		file, ok := workspaceFileByPath(snapshot.files, args.read.Path)
		matches = ok && workspace.CanonicalFileKind(file.Kind) == workspace.FileKindRegular && file.HardlinkTo == "" &&
			file.SizeBytes == proof.size && file.SHA256 == proof.fileSHA256
		return nil
	}
	if current.ProjectID != "" {
		guard, ok := t.workspaces.store.(projectTaskWorkspaceGuard)
		if !ok {
			return false, domain.NewError(domain.CodeForbidden, "project Workspace authorization is unavailable")
		}
		err = guard.WithProjectTaskWorkspaceAccess(ctx, current, false, check)
	} else {
		err = check(ctx)
	}
	return matches, err
}

// A revision can continue the same DSH session. Revalidate the exact original
// immutable read without attaching an old call to the new revision's Task Steps.
func (b *CloudDSHToolBroker) reconcileWorkspaceRangeFromPriorRevision(ctx context.Context, claimed task.Task,
	call ModelToolCall, checkpointOutput *string) (AgentToolResult, bool, error) {
	if call.Name != cloudDSHWorkspaceRangeToolName || call.TaskFence == nil || call.TaskFence.TaskRevision <= 0 || checkpointOutput == nil {
		return AgentToolResult{}, false, nil
	}
	args, ok := ParseWorkspaceRangeRepeatArguments(call.Arguments)
	if !ok {
		return AgentToolResult{}, false, nil
	}
	proof, ok := args.Result(*checkpointOutput)
	if !ok {
		return AgentToolResult{}, false, nil
	}
	details, err := b.currentWorkspaceRangeRepeatTask(ctx, claimed, call)
	if err != nil {
		return AgentToolResult{}, true, err
	}
	step, found := workspaceRangeToolStep(details, call)
	if !found || step.TaskRevision == nil || *step.TaskRevision >= call.TaskFence.TaskRevision || step.Status != task.StepSucceeded {
		return AgentToolResult{}, false, nil
	}
	digest, err := AgentToolCallRequestDigest(call)
	if err != nil || !bytes.Equal(step.RequestDigest, digest[:]) {
		return AgentToolResult{}, true, domain.NewError(domain.CodeInvalidState, "Workspace range checkpoint does not match its earlier Task step")
	}
	if matches, err := b.confirmWorkspaceRangeRepeatTarget(ctx, details, args, proof, true); err != nil || !matches {
		if err == nil {
			err = domain.NewError(domain.CodeWorkspaceConflict, "the earlier immutable Workspace range could not be confirmed")
		}
		return AgentToolResult{}, true, err
	}
	args.read.ExpectedRevision = proof.revision
	arguments, err := json.Marshal(args.read)
	if err != nil {
		return AgentToolResult{}, true, err
	}
	call.Arguments = string(arguments)
	result, err := b.workspaceTools.execute(ctx, details.Task, call, nil, true, checkpointOutput)
	return result, true, err
}

type TaskWorkspaceRangeRepeatPause struct {
	Fence            AgentInstanceFence
	TaskRevision     int64
	ThroughSequence  int64
	CheckpointDigest []byte
}

// PauseWorkspaceRangeRepeat records the verified partial progress only when
// the checkpoint still belongs to the running Task and no new input is waiting.
func (b *CloudDSHToolBroker) PauseWorkspaceRangeRepeat(ctx context.Context, claimed task.Task, call ModelToolCall,
	proof WorkspaceRangeRepeatResult, pause TaskWorkspaceRangeRepeatPause) (bool, error) {
	args, ok := ParseWorkspaceRangeRepeatArguments(call.Arguments)
	if !ok {
		return false, nil
	}
	details, err := b.currentWorkspaceRangeRepeatTask(ctx, claimed, call)
	if err != nil {
		return false, err
	}
	if matches, err := b.confirmWorkspaceRangeRepeatTarget(ctx, details, args, proof, false); err != nil || !matches {
		return false, err
	}
	current := details.Task
	path := truncateAgentRunes(args.read.Path, 240)
	summary := fmt.Sprintf("已核对 %q 在工作区版本 %d 中的字节区间 [%d, %d)。重复读取没有新结果。已保留读取结果和其他已完成步骤。任务已暂停，请补充要核对的范围或下一步目标。", path, proof.revision, proof.start, proof.end)
	step, err := newAgentStep(current.ID, maxStepSequence(details.Steps)+1, "verification", task.StepWaitingUser,
		"重复读取无新结果", summary)
	if err != nil {
		return false, err
	}
	payload, err := agentStepEvent(step, current.Usage, map[string]any{"reason": WorkspaceRangeRepeatPauseReason})
	if err != nil {
		return false, err
	}
	if pause.TaskRevision != *current.CurrentRevision || len(pause.CheckpointDigest) != sha256.Size ||
		pause.ThroughSequence != call.TaskFence.ThroughSequence || pause.Fence.AgentSessionID != current.AgentSessionID {
		return false, domain.NewError(domain.CodeInvalidState, "Workspace range repeat pause fence changed")
	}
	_, err = b.store.CommitTaskProgress(ctx, TaskProgress{TaskID: current.ID, LeaseOwner: current.Lease.Owner,
		LeaseVersion: current.Lease.Version, Status: task.StatusWaitingUser, CurrentStep: step.ID, Steps: []task.Step{step},
		Result: current.Result, Usage: current.Usage, Event: task.Event{TaskID: current.ID, Type: "task.waiting_user", Payload: payload},
		WaitingReason: WorkspaceRangeRepeatPauseReason, WorkspaceRangeRepeatPause: &pause})
	if errors.Is(err, ErrWorkspaceRangeRepeatWorkPending) || errors.Is(err, ErrTaskInputPending) {
		return false, nil
	}
	return err == nil, err
}
