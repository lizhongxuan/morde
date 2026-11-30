package app

import (
	"context"

	"morde/server/internal/domain/task"
)

// CloudDSHPlanVerificationReader reads durable check observations before the
// live Agent settles a candidate. It cannot mark a Task, candidate or check
// verified or authorize a corrective action.
type CloudDSHPlanVerificationReader interface {
	ReadCloudDSHPlanVerification(context.Context, task.Task) (*CloudDSHPlanVerification, error)
}

type CloudDSHPlanVerification struct {
	TaskRevision                int64                          `json:"task_revision"`
	PlanRevision                int64                          `json:"plan_revision"`
	PlanEventSequence           int64                          `json:"plan_event_sequence"`
	WorkspaceCheckpointRevision *int64                         `json:"workspace_checkpoint_revision,omitempty"`
	RequirementSetConfirmed     bool                           `json:"requirement_set_confirmed"`
	Checks                      []CloudDSHPlanCheckObservation `json:"checks"`
}

type CloudDSHPlanCheckObservation struct {
	CheckID           string                               `json:"check_id"`
	RequirementIDs    []task.PlanVerificationRequirementID `json:"requirement_ids"`
	Observation       TaskValidationReplayState            `json:"observation"`
	RunnerScopeProven bool                                 `json:"runner_scope_proven"`
}
