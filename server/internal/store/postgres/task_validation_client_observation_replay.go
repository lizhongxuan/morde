package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
	"morde/server/internal/domain/workspace"
)

const maxTaskValidationClientObservations = 100

// appendTaskValidationClientObservations adds only observations that still
// point to the current Task/plan/Workspace candidate and valid typed evidence.
// These user assertions are descriptive; they never set a runner check or H07.
func appendTaskValidationClientObservations(ctx context.Context, tx pgx.Tx, claim app.TaskValidationReviewClaim,
	current taskValidationReplayTask, plan task.Plan, evidence *app.TaskValidationReplayEvidence) error {
	if evidence == nil {
		return nil
	}
	evidence.ClientObservations = []app.TaskValidationClientObservationEvidence{}
	if plan.Validate() != nil || plan.RequirementManifest == nil ||
		current.workspaceID == "" || !domain.ValidWorkspaceID(current.workspaceID) ||
		!domain.ValidUserID(current.workspaceOwnerID) || !current.checkpointRevision.Valid ||
		current.checkpointRevision.Int64 < 0 || current.agentSessionID == "" || current.authVersion < 1 {
		return nil
	}
	requirementManifestSHA, err := plan.RequirementManifestDigest()
	if err != nil || requirementManifestSHA != plan.RequirementManifest.Digest {
		evidence.ClientObservationsIncomplete = true
		return nil
	}
	currentPlan, planStepSequence, err := currentCloudDSHTaskPlanForStep(ctx, tx, claim.TaskID, claim.OwnerID,
		claim.TaskRevision, plan.Revision, current.agentSessionID, current.authVersion)
	if err != nil {
		if domain.CodeOf(err) == domain.CodeNotFound || domain.CodeOf(err) == domain.CodeConflict {
			evidence.ClientObservationsIncomplete = true
			return nil
		}
		return err
	}
	if currentPlan.Revision != plan.Revision {
		evidence.ClientObservationsIncomplete = true
		return nil
	}
	var workspaceState string
	var workspaceRevision int64
	var deletedAt pgtype.Timestamptz
	err = tx.QueryRow(ctx, `SELECT state,revision,deleted_at FROM workspaces
WHERE id=$1 AND owner_id=$2 FOR SHARE`, current.workspaceID, current.workspaceOwnerID).
		Scan(&workspaceState, &workspaceRevision, &deletedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		evidence.ClientObservationsIncomplete = true
		return nil
	}
	if err != nil {
		return fmt.Errorf("read current Workspace for client observation replay: %w", err)
	}
	if workspaceState != "ready" || deletedAt.Valid || workspaceRevision != current.checkpointRevision.Int64 {
		evidence.ClientObservationsIncomplete = true
		return nil
	}
	files, emptyDirectories, directories, err := loadWorkspaceRestoreSnapshot(ctx, tx, current.workspaceID, workspaceRevision)
	if err != nil {
		return fmt.Errorf("read current Workspace manifest for client observation replay: %w", err)
	}
	workspaceManifestSHA, err := workspace.ManifestTreeWithMetadataSHA256(files, emptyDirectories, directories)
	if err != nil {
		evidence.ClientObservationsIncomplete = true
		return nil
	}
	candidate := taskCandidateObservationCandidate{
		taskID: claim.TaskID, ownerID: current.ownerID, initiatorID: current.initiatorID,
		conversationID: current.conversationID, projectID: current.projectID, taskRevision: claim.TaskRevision,
		planRevision: plan.Revision, planTaskStepSequence: planStepSequence, agentSessionID: current.agentSessionID,
		authVersion: current.authVersion, workspaceID: current.workspaceID, workspaceRevision: workspaceRevision,
		workspaceManifestSHA256: workspaceManifestSHA, plan: plan, requirementManifestSHA256: requirementManifestSHA,
	}
	rows, err := tx.Query(ctx, `SELECT id,requirement_id,client_platform,client_build_identity,client_build_identity_status,
surface,input_action,expected_postcondition,observed_result,COALESCE(evidence_artifact_id,''),COALESCE(evidence_step_id,''),
source_kind,workspace_id,workspace_revision,workspace_manifest_sha256,observed_at
FROM task_candidate_observations
WHERE owner_id=$1 AND task_id=$2 AND task_revision=$3 AND plan_revision=$4
  AND requirement_manifest_sha256=$5 AND workspace_id=$6 AND workspace_revision=$7 AND workspace_manifest_sha256=$8
ORDER BY observed_at DESC,id DESC LIMIT $9`, claim.OwnerID, claim.TaskID, claim.TaskRevision, plan.Revision,
		requirementManifestSHA, current.workspaceID, workspaceRevision, workspaceManifestSHA, maxTaskValidationClientObservations+1)
	if err != nil {
		return fmt.Errorf("read current Task client observations for validation replay: %w", err)
	}
	type replayObservationRow struct {
		value              app.TaskValidationClientObservationEvidence
		id                 int64
		requirementID      string
		observedResult     string
		artifactID, stepID string
	}
	stored := make([]replayObservationRow, 0, maxTaskValidationClientObservations+1)
	for rows.Next() {
		if len(stored) == maxTaskValidationClientObservations {
			evidence.ClientObservationsIncomplete = true
			break
		}
		var row replayObservationRow
		var sourceKind string
		if err := rows.Scan(&row.id, &row.requirementID, &row.value.ClientPlatform,
			&row.value.ClientBuildIdentity, &row.value.ClientBuildIdentityStatus, &row.value.Surface,
			&row.value.InputAction, &row.value.ExpectedPostcondition, &row.observedResult, &row.artifactID, &row.stepID,
			&sourceKind, &row.value.WorkspaceID, &row.value.WorkspaceRevision,
			&row.value.WorkspaceManifestSHA256, &row.value.ObservedAt); err != nil {
			return fmt.Errorf("scan Task client observation for validation replay: %w", err)
		}
		row.value.Source = sourceKind
		stored = append(stored, row)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("iterate Task client observations for validation replay: %w", err)
	}
	rows.Close()
	for _, row := range stored {
		observation := row.value
		observation.RequirementID = task.PlanVerificationRequirementID(row.requirementID)
		observation.ObservedResult = app.TaskCandidateObservationResult(row.observedResult)
		switch {
		case row.artifactID != "" && row.stepID == "":
			observation.EvidenceRef = app.TaskCandidateObservationEvidenceRef{Kind: app.TaskCandidateObservationEvidenceArtifact, ID: row.artifactID}
		case row.stepID != "" && row.artifactID == "":
			observation.EvidenceRef = app.TaskCandidateObservationEvidenceRef{Kind: app.TaskCandidateObservationEvidenceStep, ID: row.stepID}
		default:
			evidence.ClientObservationsIncomplete = true
			continue
		}
		request := app.TaskCandidateObservationRequest{TaskID: claim.TaskID, TaskRevision: claim.TaskRevision,
			PlanRevision: plan.Revision, RequirementID: observation.RequirementID, ClientEventID: "replay-read",
			ClientBuildIdentity: observation.ClientBuildIdentity, Surface: observation.Surface,
			InputAction: observation.InputAction, ExpectedPostcondition: observation.ExpectedPostcondition,
			ObservedResult: observation.ObservedResult, EvidenceRef: observation.EvidenceRef}
		if observation.Source != app.TaskCandidateObservationSourceClient ||
			observation.ClientBuildIdentityStatus != app.TaskCandidateObservationBuildUnverified ||
			observation.WorkspaceID != candidate.workspaceID || observation.WorkspaceRevision != candidate.workspaceRevision ||
			observation.WorkspaceManifestSHA256 != candidate.workspaceManifestSHA256 ||
			app.ValidateTaskCandidateObservationRequest(request) != nil ||
			validateTaskCandidateObservationRequirement(plan, observation.RequirementID) != nil {
			evidence.ClientObservationsIncomplete = true
			continue
		}
		if err := verifyTaskCandidateObservationEvidence(ctx, tx, candidate, observation.EvidenceRef, observation.RequirementID); err != nil {
			if domain.CodeOf(err) == domain.CodeNotFound || domain.CodeOf(err) == domain.CodeInvalidArgument {
				evidence.ClientObservationsIncomplete = true
				continue
			}
			return err
		}
		evidence.ClientObservations = append(evidence.ClientObservations, observation)
	}
	return nil
}
