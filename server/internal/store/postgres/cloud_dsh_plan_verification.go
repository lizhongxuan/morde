package postgres

import (
	"context"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
)

// ReadCloudDSHPlanVerification uses the same check bindings as final review,
// without requesting a review lease or fabricating a final Workspace proof.
func (s *Store) ReadCloudDSHPlanVerification(ctx context.Context, value task.Task) (*app.CloudDSHPlanVerification, error) {
	if ctx == nil || value.CurrentRevision == nil || value.DesiredRevision == nil ||
		*value.CurrentRevision != *value.DesiredRevision || *value.CurrentRevision < 0 {
		return nil, domain.InvalidArgument("plan_verification", "current Task revision is unavailable")
	}
	var result *app.CloudDSHPlanVerification
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		projectFence, err := lockProjectTaskWorkspaceFence(ctx, tx, value.ID, false)
		if err != nil {
			return err
		}
		fence := deferredTargetFence(value)
		current, err := lockAuthorizedAgentTask(ctx, tx, fence)
		if err != nil {
			return err
		}
		if !matchesDeferredTaskAgent(current, value) {
			return domain.NewError(domain.CodeConflict, "live Agent changed before reading plan verification")
		}
		if err := verifyProjectTaskWorkspaceFence(ctx, tx, value.ID, projectFence); err != nil {
			return err
		}
		if err := lockActiveAgentLease(ctx, tx, fence); err != nil {
			return err
		}
		identity := app.TaskValidationReviewClaim{TaskID: value.ID, OwnerID: value.OwnerID, InitiatorID: value.InitiatorID,
			ConversationID: value.ConversationID, TaskRevision: *value.CurrentRevision}
		facts, err := readTaskValidationReplayTask(ctx, tx, identity)
		if err != nil {
			return err
		}
		plan, eventSequence, err := latestTaskPlanWithSequence(ctx, tx, value.ID, identity.TaskRevision)
		if err != nil || plan == nil || plan.FixPlan == nil {
			return err
		}
		replay, err := s.loadTaskValidationPlanCheckReplay(ctx, tx, identity, *plan, facts)
		if err != nil {
			return err
		}
		result = &app.CloudDSHPlanVerification{TaskRevision: identity.TaskRevision, PlanRevision: plan.Revision, PlanEventSequence: eventSequence,
			RequirementSetConfirmed: replay.RequirementSetVerified,
			Checks:                  make([]app.CloudDSHPlanCheckObservation, 0, len(replay.Checks))}
		if facts.checkpointRevision.Valid {
			checkpoint := facts.checkpointRevision.Int64
			result.WorkspaceCheckpointRevision = &checkpoint
		}
		for _, check := range replay.Checks {
			result.Checks = append(result.Checks, app.CloudDSHPlanCheckObservation{CheckID: check.CheckID,
				RequirementIDs: check.RequirementIDs, Observation: check.Status, RunnerScopeProven: check.ActualCoverageVerified})
		}
		return nil
	})
	return result, err
}

var _ app.CloudDSHPlanVerificationReader = (*Store)(nil)
