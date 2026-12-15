package app

import (
	"context"

	"morde/server/internal/domain"
)

// TaskPlanChildWaitRebind identifies one existing waiting child execution.
// The Worker supplies its current server-issued fence; the Store derives the
// prior identity and checkpoint from the durable wait and Attempt.
type TaskPlanChildWaitRebind struct {
	Fence        AgentInstanceFence
	AttemptID    string
	WaitSequence int64
}

// TaskPlanChildWaitTarget is resolved from the server's persisted delegation,
// not from model-supplied step, Task or session identities.
type TaskPlanChildWaitTarget struct {
	TaskRevision              int64
	PlanRevision              int64
	PlanStepID                string
	AttemptID                 string
	ChildSessionID            string
	CheckpointThroughSequence int64
	CheckpointDigest          []byte
}

type TaskPlanChildWaitTargetStore interface {
	ResolveTaskPlanChildWaitTarget(context.Context, AgentInstanceFence, string) (TaskPlanChildWaitTarget, error)
}

type TaskPlanChildWaitRebindStore interface {
	RebindTaskPlanChildWait(context.Context, TaskPlanChildWaitRebind) (bool, error)
}

// RebindPlanChildWait is available only to the trusted session Worker. The
// Store rechecks the original child, attempt, wait, stop proof and active fence.
func (s *AgentChildSessionService) RebindPlanChildWait(ctx context.Context, input TaskPlanChildWaitRebind) (bool, error) {
	if s == nil || ctx == nil || input.Fence.Validate() != nil {
		return false, domain.InvalidArgument("task_step_wait", "step wait recovery identity is invalid")
	}
	store, ok := s.store.(TaskPlanChildWaitRebindStore)
	if !ok {
		return false, domain.NewError(domain.CodeUnsupported, "step wait recovery storage is unavailable")
	}
	return store.RebindTaskPlanChildWait(ctx, input)
}

// LookupPlanChildWait keeps recovery on the original server-recorded call;
// model-supplied IDs alone never authorize a child or its event source.
func (s *AgentChildSessionService) LookupPlanChildWait(ctx context.Context, input TaskPlanStepWaitLookup) (TaskPlanStepWaitLookupResult, bool, error) {
	if s == nil || ctx == nil || input.Fence.Validate() != nil {
		return TaskPlanStepWaitLookupResult{}, false, domain.InvalidArgument("task_step_wait", "step wait lookup identity is invalid")
	}
	store, ok := s.store.(interface {
		LookupTaskPlanStepWait(context.Context, TaskPlanStepWaitLookup) (TaskPlanStepWaitLookupResult, bool, error)
	})
	if !ok {
		return TaskPlanStepWaitLookupResult{}, false, domain.NewError(domain.CodeUnsupported, "step wait lookup storage is unavailable")
	}
	return store.LookupTaskPlanStepWait(ctx, input)
}

func (s *AgentChildSessionService) ActivatePlanChildWait(ctx context.Context, input TaskPlanStepWaitActivation) (TaskPlanStepWait, error) {
	if s == nil || ctx == nil || input.Fence.Validate() != nil {
		return TaskPlanStepWait{}, domain.InvalidArgument("task_step_wait", "step wait activation identity is invalid")
	}
	store, ok := s.store.(interface {
		ActivateTaskPlanStepWait(context.Context, TaskPlanStepWaitActivation) (TaskPlanStepWait, error)
	})
	if !ok {
		return TaskPlanStepWait{}, domain.NewError(domain.CodeUnsupported, "step wait activation storage is unavailable")
	}
	return store.ActivateTaskPlanStepWait(ctx, input)
}

// ReleasePlanChildWaits parks only after the previous Agent has a verified
// stop receipt. The Store rechecks every node, source and checkpoint.
func (s *AgentChildSessionService) ReleasePlanChildWaits(ctx context.Context, input TaskPlanStepWaitRelease) error {
	if s == nil || ctx == nil || input.Fence.Validate() != nil {
		return domain.InvalidArgument("task_step_wait", "step wait release identity is invalid")
	}
	store, ok := s.store.(interface {
		ReleaseTaskPlanStepWaits(context.Context, TaskPlanStepWaitRelease) error
	})
	if !ok {
		return domain.NewError(domain.CodeUnsupported, "step wait release storage is unavailable")
	}
	return store.ReleaseTaskPlanStepWaits(ctx, input)
}

// CanReleasePlanChildWaits is only a snapshot; ReleasePlanChildWaits repeats
// the complete decision after the actual Agent process has stopped.
func (s *AgentChildSessionService) CanReleasePlanChildWaits(ctx context.Context, input TaskPlanStepWaitRelease) (bool, error) {
	if s == nil || ctx == nil || input.Fence.Validate() != nil {
		return false, domain.InvalidArgument("task_step_wait", "step wait release identity is invalid")
	}
	store, ok := s.store.(interface {
		CanReleaseTaskPlanStepWaits(context.Context, TaskPlanStepWaitRelease) (bool, error)
	})
	if !ok {
		return false, domain.NewError(domain.CodeUnsupported, "step wait release check is unavailable")
	}
	return store.CanReleaseTaskPlanStepWaits(ctx, input)
}

// ConsumeVerifiedPlanChildWait is called only after the trusted Worker has
// decoded the child's saved checkpoint and verified its exact wake result.
func (s *AgentChildSessionService) ConsumeVerifiedPlanChildWait(ctx context.Context, input TaskPlanStepWaitConsumption) (bool, error) {
	if s == nil || ctx == nil || input.Fence.Validate() != nil {
		return false, domain.InvalidArgument("task_step_wait", "step wait consumption identity is invalid")
	}
	store, ok := s.store.(interface {
		ConsumeTaskPlanStepWait(context.Context, TaskPlanStepWaitConsumption) (bool, error)
	})
	if !ok {
		return false, domain.NewError(domain.CodeUnsupported, "step wait consumption storage is unavailable")
	}
	return store.ConsumeTaskPlanStepWait(ctx, input)
}
