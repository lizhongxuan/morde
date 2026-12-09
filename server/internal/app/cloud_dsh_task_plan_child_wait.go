package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"time"

	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
)

// PrepareChildTaskWait stages and activates an initial wait only for the
// server-verified direct child and its checkpointed tool call. The Worker
// must first look up any existing call and use the recovery path instead.
// Neither an activated wait nor its registration is a model-visible result.
func (b *CloudDSHToolBroker) PrepareChildTaskWait(ctx context.Context, claimed task.Task, call ModelToolCall,
	fence AgentInstanceFence, childCheckpointDigest []byte) (TaskPlanStepWait, error) {
	if b == nil || ctx == nil || fence.Validate() != nil || call.Name != CloudDSHTaskWaitToolName ||
		!ValidDSHModelToolCallID(call.CallID) || call.TaskFence == nil || len(childCheckpointDigest) != sha256.Size {
		return TaskPlanStepWait{}, domain.InvalidArgument("task_step_wait", "step wait identity is invalid")
	}
	callFence := call.TaskFence
	if callFence.TaskID != fence.TaskID || callFence.OwnerID != fence.OwnerID || callFence.InitiatorID != fence.InitiatorID ||
		callFence.AgentRootSessionID != fence.AgentSessionID || callFence.AgentSessionID == fence.AgentSessionID ||
		!ValidDSHModelToolCallID(callFence.AgentSessionID) || callFence.AgentInstanceID != fence.AgentInstanceID ||
		callFence.AgentGeneration != fence.AgentGeneration || callFence.LeaseOwner != fence.LeaseOwner ||
		callFence.LeaseVersion != fence.LeaseVersion || callFence.AuthorizationVersion != fence.AuthorizationVersion ||
		callFence.EngineVersion != fence.EngineVersion || callFence.ProfileVersion != fence.ProfileVersion ||
		callFence.ThroughSequence < 0 {
		return TaskPlanStepWait{}, domain.NewError(domain.CodeForbidden, "step wait does not match the authorized child")
	}
	childArgs, err := parseCloudDSHTaskChildWaitArguments(call.Arguments)
	if err != nil {
		return TaskPlanStepWait{}, err
	}
	args := childArgs.Wait
	details, err := b.currentServerTask(ctx, claimed)
	if err != nil {
		return TaskPlanStepWait{}, err
	}
	current := details.Task
	if current.ID != fence.TaskID || current.OwnerID != fence.OwnerID || current.InitiatorID != fence.InitiatorID ||
		current.AgentSessionID != fence.AgentSessionID || current.AgentInstanceID != fence.AgentInstanceID ||
		current.AgentGeneration != fence.AgentGeneration || current.Lease.Owner != fence.LeaseOwner ||
		current.Lease.Version != fence.LeaseVersion || current.Authorization.Version != fence.AuthorizationVersion ||
		current.CurrentRevision == nil || current.DesiredRevision == nil || *current.CurrentRevision != *current.DesiredRevision ||
		callFence.TaskRevision != *current.CurrentRevision {
		return TaskPlanStepWait{}, domain.NewError(domain.CodeConflict, "step wait Task changed")
	}
	reader, hasReader := b.store.(TaskPlanDAGContractReader)
	targets, hasTargets := b.store.(TaskPlanChildWaitTargetStore)
	waits, hasWaits := b.store.(TaskPlanStepWaitStore)
	if !hasReader || !hasTargets || !hasWaits {
		return TaskPlanStepWait{}, domain.NewError(domain.CodeUnsupported, "step wait storage is unavailable")
	}
	version, err := reader.ReadTaskPlanDAGContract(ctx, current)
	if err != nil {
		return TaskPlanStepWait{}, err
	}
	if version != 1 {
		return TaskPlanStepWait{}, domain.NewError(domain.CodeForbidden, "step waits require a delegated Task plan")
	}
	target, err := targets.ResolveTaskPlanChildWaitTarget(ctx, fence, callFence.AgentSessionID)
	if err != nil {
		return TaskPlanStepWait{}, err
	}
	if target.ChildSessionID != callFence.AgentSessionID || target.TaskRevision != callFence.TaskRevision ||
		target.CheckpointThroughSequence != callFence.ThroughSequence ||
		!bytes.Equal(target.CheckpointDigest, childCheckpointDigest) {
		return TaskPlanStepWait{}, domain.NewError(domain.CodeConflict, "step wait checkpoint changed")
	}
	admissionDigest, err := AgentToolCallRequestDigest(call)
	if err != nil {
		return TaskPlanStepWait{}, err
	}
	operationKey, err := cloudDSHTaskWaitOperationKey()
	if err != nil {
		return TaskPlanStepWait{}, err
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	recheckAt, expiresAt := cloudDSHTaskWaitExpiry(now, args)
	sources := make([]TaskPlanStepWaitSourceRequest, 0, len(childArgs.WakeSources))
	for _, source := range childArgs.WakeSources {
		sources = append(sources, TaskPlanStepWaitSourceRequest{Kind: source.Kind, ID: source.ID, EventType: source.EventType})
	}
	registration := TaskPlanStepWaitRegistration{
		Fence: fence, PlanRevision: target.PlanRevision, PlanStepID: target.PlanStepID,
		AttemptID: target.AttemptID, ChildSessionID: target.ChildSessionID, AdmissionDigest: admissionDigest[:], WakeSources: sources,
		Wait: task.TaskWaitRegistration{
			TaskID: current.ID, OwnerID: current.OwnerID, TaskRevision: target.TaskRevision,
			CallID: call.CallID, OperationKey: operationKey, LeaseOwner: fence.LeaseOwner, LeaseVersion: fence.LeaseVersion,
			AuthorizationVersion: fence.AuthorizationVersion, AgentInstanceID: fence.AgentInstanceID,
			AgentGeneration: fence.AgentGeneration, AgentSessionID: target.ChildSessionID,
			CheckpointThroughSequence: target.CheckpointThroughSequence, CheckpointDigest: append([]byte(nil), target.CheckpointDigest...),
			BlockedRequirementIDs: append([]string(nil), args.BlockedRequirementIDs...),
			ResourceIDs:           append([]string(nil), args.ResourceIDs...), WakeEventTypes: append([]string(nil), args.WakeEventTypes...),
			RecheckAt: recheckAt, ExpiresAt: expiresAt, ExpiryAction: task.WaitExpiryAction(args.ExpiryAction),
		},
	}
	wait, err := waits.RegisterTaskPlanStepWait(ctx, registration)
	if err != nil {
		return TaskPlanStepWait{}, err
	}
	activated, err := waits.ActivateTaskPlanStepWait(ctx, TaskPlanStepWaitActivation{
		Fence: fence, TaskRevision: target.TaskRevision, AttemptID: target.AttemptID, WaitSequence: wait.WaitSequence,
	})
	if err != nil {
		return TaskPlanStepWait{}, err
	}
	if activated.TaskID != current.ID || activated.OwnerID != current.OwnerID || activated.AttemptID != target.AttemptID ||
		activated.ChildSessionID != target.ChildSessionID || activated.CallID != call.CallID ||
		activated.WaitSequence != wait.WaitSequence || activated.TaskRevision != target.TaskRevision ||
		activated.CheckpointThroughSequence != target.CheckpointThroughSequence ||
		!bytes.Equal(activated.CheckpointDigest, target.CheckpointDigest) ||
		(activated.State != task.WaitStateActive && activated.State != task.WaitStateReady) {
		return TaskPlanStepWait{}, domain.NewError(domain.CodeConflict, "step wait activation changed")
	}
	return activated, nil
}
