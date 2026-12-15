package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/project"
	"morde/server/internal/domain/task"
	"morde/server/internal/domain/workspace"
)

type taskCandidateObservationCandidate struct {
	taskID, ownerID, initiatorID, conversationID, projectID string
	agentSessionID                                          string
	taskRevision, planRevision, planTaskStepSequence        int64
	authVersion                                             int64
	workspaceID                                             string
	workspaceRevision                                       int64
	workspaceManifestSHA256                                 string
	requirementManifestSHA256                               string
	plan                                                    task.Plan
}

type taskCandidateObservationRequestDigest struct {
	Request                   app.TaskCandidateObservationRequest `json:"request"`
	OwnerID                   string                              `json:"owner_id"`
	ObserverID                string                              `json:"observer_id"`
	ClientInstallationID      string                              `json:"client_installation_id"`
	ClientPlatform            string                              `json:"client_platform"`
	RequirementManifestSHA256 string                              `json:"requirement_manifest_sha256"`
	WorkspaceID               string                              `json:"workspace_id"`
	WorkspaceRevision         int64                               `json:"workspace_revision"`
	WorkspaceManifestSHA256   string                              `json:"workspace_manifest_sha256"`
	Source                    string                              `json:"source"`
}

func (s *Store) RecordCandidateObservation(ctx context.Context,
	command app.TaskCandidateObservationCommand) (app.TaskCandidateObservation, bool, error) {
	request := command.Request
	if s == nil || s.pool == nil || ctx == nil || !domain.ValidUserID(command.ObserverID) ||
		!domain.ValidClientInstallationID(command.ClientInstallationID) || !domain.ValidTokenID(command.SessionTokenID) ||
		app.ValidateTaskCandidateObservationRequest(request) != nil {
		return app.TaskCandidateObservation{}, false, domain.InvalidArgument("task_candidate_observation", "Task candidate observation command is invalid")
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return app.TaskCandidateObservation{}, false, fmt.Errorf("begin Task candidate observation: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	platform, err := lockTaskCandidateObservationInstallation(ctx, tx, command.ObserverID,
		command.ClientInstallationID, command.SessionTokenID)
	if err != nil {
		return app.TaskCandidateObservation{}, false, err
	}
	candidate, err := lockCurrentTaskCandidateObservationCandidate(ctx, tx, command.ObserverID, request.TaskID,
		request.TaskRevision, request.PlanRevision)
	if err != nil {
		return app.TaskCandidateObservation{}, false, err
	}
	if err := validateTaskCandidateObservationRequirement(candidate.plan, request.RequirementID); err != nil {
		return app.TaskCandidateObservation{}, false, err
	}
	digestPayload := taskCandidateObservationRequestDigest{
		Request: request, OwnerID: candidate.ownerID, ObserverID: command.ObserverID, ClientInstallationID: command.ClientInstallationID,
		ClientPlatform: platform, RequirementManifestSHA256: candidate.requirementManifestSHA256,
		WorkspaceID: candidate.workspaceID, WorkspaceRevision: candidate.workspaceRevision,
		WorkspaceManifestSHA256: candidate.workspaceManifestSHA256, Source: app.TaskCandidateObservationSourceClient,
	}
	digestBytes, err := json.Marshal(digestPayload)
	if err != nil {
		return app.TaskCandidateObservation{}, false, fmt.Errorf("encode Task candidate observation identity: %w", err)
	}
	requestDigest := sha256.Sum256(digestBytes)

	previous, found, err := findTaskCandidateObservationByEvent(ctx, tx, command, candidate)
	if err != nil {
		return app.TaskCandidateObservation{}, false, err
	}
	if found {
		if previous.requestSHA256 != hex.EncodeToString(requestDigest[:]) {
			return app.TaskCandidateObservation{}, false, domain.NewError(domain.CodeIdempotencyConflict,
				"Task candidate observation event was already used for a different candidate or statement")
		}
		if err := tx.Commit(ctx); err != nil {
			return app.TaskCandidateObservation{}, false, fmt.Errorf("commit replayed Task candidate observation: %w", err)
		}
		return previous.value, false, nil
	}
	if err := verifyTaskCandidateObservationEvidence(ctx, tx, candidate, request.EvidenceRef, request.RequirementID); err != nil {
		return app.TaskCandidateObservation{}, false, err
	}

	var result app.TaskCandidateObservation
	err = tx.QueryRow(ctx, `INSERT INTO task_candidate_observations
(task_id,owner_id,observer_id,client_installation_id,client_platform,task_revision,plan_revision,requirement_id,
 requirement_manifest_sha256,workspace_id,workspace_revision,workspace_manifest_sha256,client_event_id,
 client_build_identity,client_build_identity_status,surface,input_action,expected_postcondition,observed_result,
 evidence_artifact_id,evidence_step_id,source_kind,request_sha256)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23)
RETURNING id,observed_at`, request.TaskID, candidate.ownerID, command.ObserverID, command.ClientInstallationID,
		platform, request.TaskRevision, request.PlanRevision, string(request.RequirementID), candidate.requirementManifestSHA256,
		candidate.workspaceID, candidate.workspaceRevision, candidate.workspaceManifestSHA256, request.ClientEventID,
		request.ClientBuildIdentity, app.TaskCandidateObservationBuildUnverified,
		request.Surface, request.InputAction, request.ExpectedPostcondition, string(request.ObservedResult),
		observationEvidenceID(request.EvidenceRef, app.TaskCandidateObservationEvidenceArtifact),
		observationEvidenceID(request.EvidenceRef, app.TaskCandidateObservationEvidenceStep),
		app.TaskCandidateObservationSourceClient, requestDigest[:]).Scan(&result.ID, &result.ObservedAt)
	if err != nil {
		return app.TaskCandidateObservation{}, false, fmt.Errorf("append Task candidate observation: %w", err)
	}
	if err := invalidateActiveTaskValidationReviewForObservation(ctx, tx, request.TaskID, request.TaskRevision); err != nil {
		return app.TaskCandidateObservation{}, false, err
	}
	result.TaskID = request.TaskID
	result.OwnerID = candidate.ownerID
	result.ObserverID = command.ObserverID
	result.ClientInstallationID = command.ClientInstallationID
	result.ClientPlatform = platform
	result.TaskRevision = candidate.taskRevision
	result.PlanRevision = candidate.planRevision
	result.RequirementID = request.RequirementID
	result.RequirementManifestSHA256 = candidate.requirementManifestSHA256
	result.WorkspaceID = candidate.workspaceID
	result.WorkspaceRevision = candidate.workspaceRevision
	result.WorkspaceManifestSHA256 = candidate.workspaceManifestSHA256
	result.ClientEventID = request.ClientEventID
	result.ClientBuildIdentity = request.ClientBuildIdentity
	result.ClientBuildIdentityStatus = app.TaskCandidateObservationBuildUnverified
	result.Surface = request.Surface
	result.InputAction = request.InputAction
	result.ExpectedPostcondition = request.ExpectedPostcondition
	result.ObservedResult = request.ObservedResult
	result.EvidenceRef = request.EvidenceRef
	result.Source = app.TaskCandidateObservationSourceClient
	if err := tx.Commit(ctx); err != nil {
		return app.TaskCandidateObservation{}, false, fmt.Errorf("commit Task candidate observation: %w", err)
	}
	return result, true, nil
}

// invalidateActiveTaskValidationReviewForObservation serializes a newly
// persisted client observation with review claiming and completion. The Task
// row is already locked by lockCurrentTaskCandidateObservationCandidate, so
// this keeps the same Task -> review lock order as review completion. Locking
// pending rows matters: ClaimTaskValidationReviews uses SKIP LOCKED and must
// either claim after this observation commits or leave the row for a later
// claim.
func invalidateActiveTaskValidationReviewForObservation(ctx context.Context, tx pgx.Tx, taskID string,
	taskRevision int64) error {
	var state string
	err := tx.QueryRow(ctx, `SELECT state FROM task_validation_reviews
WHERE task_id=$1 AND task_revision=$2 FOR UPDATE`, taskID, taskRevision).Scan(&state)
	if errors.Is(err, pgx.ErrNoRows) {
		// The Task may still be running. Its completion transaction will enqueue
		// the review after this Task-locked observation commits.
		return nil
	}
	if err != nil {
		return fmt.Errorf("lock Task validation review after candidate observation: %w", err)
	}
	if state != "processing" {
		// Pending is protected by the row lock above. Reviewed is intentionally
		// terminal: its historical result and any published reply are immutable,
		// while the new client assertion is available through the observation API.
		return nil
	}
	result, err := tx.Exec(ctx, `UPDATE task_validation_reviews
SET state='pending',claim_generation=claim_generation+1,available_at=clock_timestamp(),
    lease_owner=NULL,lease_expires_at=NULL,updated_at=clock_timestamp()
WHERE task_id=$1 AND task_revision=$2 AND state='processing'`, taskID, taskRevision)
	if err != nil {
		return fmt.Errorf("invalidate active Task validation review after candidate observation: %w", err)
	}
	if result.RowsAffected() != 1 {
		return domain.NewError(domain.CodeConflict, "Task validation review changed while recording candidate observation")
	}
	return nil
}

func (s *Store) ReadCurrentCandidateObservations(ctx context.Context, observerID, installationID, tokenID, taskID string,
	taskRevision, planRevision int64) ([]app.TaskCandidateObservation, error) {
	if s == nil || s.pool == nil || ctx == nil || !domain.ValidUserID(observerID) || !domain.ValidClientInstallationID(installationID) ||
		!domain.ValidTokenID(tokenID) || !domain.ValidTaskID(taskID) || taskRevision < 0 || planRevision < 1 {
		return nil, domain.InvalidArgument("task_candidate_observation", "Task candidate observation read is invalid")
	}
	var observations []app.TaskCandidateObservation
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		if _, err := lockTaskCandidateObservationInstallation(ctx, tx, observerID, installationID, tokenID); err != nil {
			return err
		}
		candidate, err := lockCurrentTaskCandidateObservationCandidate(ctx, tx, observerID, taskID, taskRevision, planRevision)
		if domain.CodeOf(err) == domain.CodeConflict {
			// A caller holding a former revision sees no observations for it.
			observations = []app.TaskCandidateObservation{}
			return nil
		}
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT id,task_id,owner_id,observer_id,client_installation_id,client_platform,
task_revision,plan_revision,requirement_id,requirement_manifest_sha256,workspace_id,workspace_revision,
workspace_manifest_sha256,client_event_id,client_build_identity,client_build_identity_status,surface,input_action,expected_postcondition,observed_result,
COALESCE(evidence_artifact_id,''),COALESCE(evidence_step_id,''),source_kind,observed_at
FROM task_candidate_observations
WHERE task_id=$1 AND task_revision=$2 AND plan_revision=$3 AND requirement_manifest_sha256=$4
  AND workspace_id=$5 AND workspace_revision=$6 AND workspace_manifest_sha256=$7
ORDER BY observed_at DESC,id DESC LIMIT $8`, taskID, candidate.taskRevision, candidate.planRevision,
			candidate.requirementManifestSHA256, candidate.workspaceID, candidate.workspaceRevision,
			candidate.workspaceManifestSHA256, maxTaskValidationClientObservations+1)
		if err != nil {
			return fmt.Errorf("read current Task candidate observations: %w", err)
		}
		defer rows.Close()
		observations = make([]app.TaskCandidateObservation, 0)
		for rows.Next() {
			var value app.TaskCandidateObservation
			var requirementID, observedResult, artifactID, stepID string
			if err := rows.Scan(&value.ID, &value.TaskID, &value.OwnerID, &value.ObserverID, &value.ClientInstallationID,
				&value.ClientPlatform, &value.TaskRevision, &value.PlanRevision, &requirementID,
				&value.RequirementManifestSHA256, &value.WorkspaceID, &value.WorkspaceRevision,
				&value.WorkspaceManifestSHA256, &value.ClientEventID, &value.ClientBuildIdentity,
				&value.ClientBuildIdentityStatus, &value.Surface, &value.InputAction,
				&value.ExpectedPostcondition, &observedResult, &artifactID, &stepID, &value.Source, &value.ObservedAt); err != nil {
				return fmt.Errorf("scan current Task candidate observation: %w", err)
			}
			value.RequirementID = task.PlanVerificationRequirementID(requirementID)
			value.ObservedResult = app.TaskCandidateObservationResult(observedResult)
			if artifactID != "" {
				value.EvidenceRef = app.TaskCandidateObservationEvidenceRef{Kind: app.TaskCandidateObservationEvidenceArtifact, ID: artifactID}
			} else {
				value.EvidenceRef = app.TaskCandidateObservationEvidenceRef{Kind: app.TaskCandidateObservationEvidenceStep, ID: stepID}
			}
			observations = append(observations, value)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	if observations == nil {
		return []app.TaskCandidateObservation{}, nil
	}
	return observations, nil
}

func lockTaskCandidateObservationInstallation(ctx context.Context, tx pgx.Tx, observerID, installationID, tokenID string) (string, error) {
	var platform string
	err := tx.QueryRow(ctx, `SELECT installation.platform
FROM client_installations installation
JOIN tokens session ON session.client_installation_id=installation.id
JOIN users account ON account.id=installation.owner_id
WHERE installation.id=$1 AND installation.owner_id=$2 AND installation.platform='desktop'
  AND installation.revoked_at IS NULL AND (installation.expires_at IS NULL OR installation.expires_at>clock_timestamp())
  AND session.id=$3 AND session.owner_id=$2 AND session.kind='session' AND session.revoked_at IS NULL
  AND session.expires_at>clock_timestamp() AND cardinality(session.scopes)=0 AND account.status='approved'
FOR SHARE OF installation,session,account`, installationID, observerID, tokenID).Scan(&platform)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", domain.NewError(domain.CodeUnauthenticated, "active authenticated desktop session required")
	}
	if err != nil {
		return "", fmt.Errorf("verify Task candidate observation installation: %w", err)
	}
	return platform, nil
}

func lockCurrentTaskCandidateObservationCandidate(ctx context.Context, tx pgx.Tx, observerID, taskID string,
	taskRevision, planRevision int64) (taskCandidateObservationCandidate, error) {
	var candidate taskCandidateObservationCandidate
	var currentRevision, desiredRevision int64
	var workspaceOwnerID string
	var workspaceRevision pgtype.Int8
	err := tx.QueryRow(ctx, `SELECT owner_id,initiator_id,conversation_id,COALESCE(project_id,''),current_revision,desired_revision,
COALESCE(workspace_id,''),COALESCE(workspace_owner_id,owner_id),workspace_checkpoint_revision,
COALESCE(agent_session_id,''),auth_version
FROM tasks WHERE id=$1 FOR UPDATE`, taskID).Scan(&candidate.ownerID, &candidate.initiatorID, &candidate.conversationID,
		&candidate.projectID, &currentRevision, &desiredRevision, &candidate.workspaceID, &workspaceOwnerID, &workspaceRevision,
		&candidate.agentSessionID, &candidate.authVersion)
	if errors.Is(err, pgx.ErrNoRows) {
		return taskCandidateObservationCandidate{}, domain.NewError(domain.CodeNotFound, "Task candidate observation target not found")
	}
	if err != nil {
		return taskCandidateObservationCandidate{}, fmt.Errorf("read Task candidate observation Task: %w", err)
	}
	candidate.taskID = taskID
	if observerID != candidate.ownerID && observerID != candidate.initiatorID {
		return taskCandidateObservationCandidate{}, domain.NewError(domain.CodeNotFound, "Task candidate observation target not found")
	}
	if candidate.projectID != "" {
		if _, _, err := lockProjectForActorInTx(ctx, tx, observerID, candidate.projectID, project.RoleViewer, false); err != nil {
			return taskCandidateObservationCandidate{}, domain.NewError(domain.CodeNotFound, "Task candidate observation target not found")
		}
		conversationValue, err := loadProjectConversationForActorInTx(ctx, tx, observerID, candidate.projectID, candidate.conversationID, false)
		if err != nil || conversationValue.OwnerID != candidate.ownerID {
			return taskCandidateObservationCandidate{}, domain.NewError(domain.CodeNotFound, "Task candidate observation target not found")
		}
	}
	if currentRevision != taskRevision || desiredRevision != taskRevision {
		return taskCandidateObservationCandidate{}, domain.NewError(domain.CodeConflict, "Task candidate revision is no longer current")
	}
	candidate.taskRevision = currentRevision
	if !workspaceRevision.Valid || candidate.workspaceID == "" || !domain.ValidWorkspaceID(candidate.workspaceID) ||
		!domain.ValidUserID(workspaceOwnerID) || workspaceRevision.Int64 < 0 {
		return taskCandidateObservationCandidate{}, domain.NewError(domain.CodeConflict, "Task has no current immutable Workspace candidate")
	}
	candidate.workspaceRevision = workspaceRevision.Int64
	var workspaceState string
	var currentWorkspaceRevision int64
	var deletedAt pgtype.Timestamptz
	err = tx.QueryRow(ctx, `SELECT state,revision,deleted_at FROM workspaces
WHERE id=$1 AND owner_id=$2 FOR SHARE`, candidate.workspaceID, workspaceOwnerID).
		Scan(&workspaceState, &currentWorkspaceRevision, &deletedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return taskCandidateObservationCandidate{}, domain.NewError(domain.CodeConflict, "Task Workspace candidate is unavailable")
	}
	if err != nil {
		return taskCandidateObservationCandidate{}, fmt.Errorf("read Task candidate Workspace: %w", err)
	}
	if workspaceState != "ready" || deletedAt.Valid || currentWorkspaceRevision != candidate.workspaceRevision {
		return taskCandidateObservationCandidate{}, domain.NewError(domain.CodeConflict,
			fmt.Sprintf("Task Workspace candidate revision is no longer current (state=%s, workspace_revision=%d, task_checkpoint=%d, deleted=%t)",
				workspaceState, currentWorkspaceRevision, candidate.workspaceRevision, deletedAt.Valid))
	}
	files, emptyDirectories, directories, err := loadWorkspaceRestoreSnapshot(ctx, tx, candidate.workspaceID, candidate.workspaceRevision)
	if err != nil {
		return taskCandidateObservationCandidate{}, err
	}
	candidate.workspaceManifestSHA256, err = workspace.ManifestTreeWithMetadataSHA256(files, emptyDirectories, directories)
	if err != nil {
		return taskCandidateObservationCandidate{}, domain.NewError(domain.CodeConflict, "Task Workspace candidate manifest is invalid")
	}
	plan, planTaskStepSequence, err := currentCloudDSHTaskPlanForStep(ctx, tx, taskID, candidate.ownerID,
		taskRevision, planRevision, candidate.agentSessionID, candidate.authVersion)
	if err != nil {
		return taskCandidateObservationCandidate{}, err
	}
	if plan.Revision != planRevision || plan.RequirementManifest == nil {
		return taskCandidateObservationCandidate{}, domain.NewError(domain.CodeConflict, "Task candidate plan revision is no longer current")
	}
	requirementManifestSHA256, err := plan.RequirementManifestDigest()
	if err != nil || requirementManifestSHA256 != plan.RequirementManifest.Digest {
		return taskCandidateObservationCandidate{}, domain.NewError(domain.CodeInvalidState, "current Task requirement manifest is invalid")
	}
	candidate.planRevision = plan.Revision
	candidate.planTaskStepSequence = planTaskStepSequence
	candidate.plan = plan
	candidate.requirementManifestSHA256 = requirementManifestSHA256
	return candidate, nil
}

func validateTaskCandidateObservationRequirement(plan task.Plan, requirementID task.PlanVerificationRequirementID) error {
	if plan.RequirementManifest == nil {
		return domain.NewError(domain.CodeConflict, "Task candidate requirement manifest is unavailable")
	}
	for _, obligation := range plan.RequirementManifest.Obligations {
		if obligation.ID == requirementID {
			return nil
		}
	}
	return domain.NewError(domain.CodeConflict, "Task requirement is not in the current manifest")
}

func verifyTaskCandidateObservationEvidence(ctx context.Context, tx pgx.Tx, candidate taskCandidateObservationCandidate,
	ref app.TaskCandidateObservationEvidenceRef, requirementID task.PlanVerificationRequirementID) error {
	switch ref.Kind {
	case app.TaskCandidateObservationEvidenceStep:
		var planStepID string
		err := tx.QueryRow(ctx, `SELECT binding.plan_step_id
FROM task_steps step
JOIN task_plan_step_execution_bindings binding
  ON binding.owner_id=$2 AND binding.task_id=step.task_id AND binding.task_revision=step.task_revision
 AND binding.plan_revision=$5 AND binding.execution_kind='operation'
 AND binding.agent_session_id=step.agent_session_id AND binding.call_id=step.tool_call_key
 AND binding.tool_name=step.tool_name AND binding.request_digest=step.request_digest
JOIN task_operations operation ON operation.id=binding.execution_id AND operation.task_id=binding.task_id
WHERE step.task_id=$1 AND step.id=$3 AND step.task_revision=$4 AND step.status='succeeded' AND step.detail_state<>'expired'
  AND step.sequence>$6
  AND (
    step.agent_session_id=$7 OR EXISTS (
      SELECT 1 FROM task_agent_sessions child
      JOIN task_steps child_step
        ON child_step.task_id=child.task_id AND child_step.id=child.step_id
       AND child_step.status IN ('running','succeeded')
      JOIN task_plan_step_execution_bindings delegated
        ON delegated.owner_id=child.owner_id AND delegated.task_id=child.task_id
       AND delegated.task_revision=$4 AND delegated.plan_revision=$5
       AND delegated.plan_step_id=binding.plan_step_id
       AND delegated.execution_kind='child_session' AND delegated.execution_id=child.session_id
       AND delegated.agent_session_id=$7 AND delegated.authorization_version=$8
       AND (binding.attempt_id IS NULL OR delegated.attempt_id=binding.attempt_id)
      WHERE child.task_id=step.task_id AND child.owner_id=$2
        AND child.session_id=step.agent_session_id AND child.parent_session_id=$7
        AND child.task_revision=$4 AND child.cancel_requested_at IS NULL
        AND child.allowed_tools ? step.tool_name
    )
  )
  AND binding.authorization_version=$8
  AND operation.task_revision=$4 AND operation.call_id=binding.call_id AND operation.tool_name=binding.tool_name
  AND operation.request_hash=binding.request_digest AND operation.status='succeeded'
  AND operation.workspace_id=$9 AND operation.workspace_checkpoint_revision=$10
ORDER BY binding.created_at DESC LIMIT 1 FOR SHARE OF step,binding,operation`, candidate.taskID,
			candidate.ownerID, ref.ID, candidate.taskRevision, candidate.planRevision, candidate.planTaskStepSequence,
			candidate.agentSessionID, candidate.authVersion, candidate.workspaceID, candidate.workspaceRevision).Scan(&planStepID)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeNotFound, "step evidence is not bound to a successful operation on the current candidate")
		}
		if err != nil {
			return fmt.Errorf("verify current candidate operation/step binding: %w", err)
		}
		if !taskCandidateObservationPlanStepCoversRequirement(candidate.plan, planStepID, requirementID) {
			return domain.NewError(domain.CodeNotFound, "successful operation step does not verify this Task requirement")
		}
		return nil
	case app.TaskCandidateObservationEvidenceArtifact:
		var exists bool
		err := tx.QueryRow(ctx, `SELECT EXISTS (
  SELECT 1 FROM task_artifacts artifact
  JOIN task_steps step ON step.task_id=artifact.task_id AND step.id=artifact.step_id
  JOIN workspace_revision_files file ON file.workspace_id=artifact.workspace_id AND file.file_path=artifact.path
    AND file.valid_from_revision<=artifact.workspace_revision
    AND (file.valid_to_revision IS NULL OR file.valid_to_revision>artifact.workspace_revision)
  WHERE artifact.task_id=$1 AND artifact.id=$2 AND artifact.workspace_id=$3
    AND artifact.workspace_revision=$4 AND artifact.size_bytes=file.size_bytes AND artifact.sha256=file.sha256
    AND step.task_revision=$5 AND step.status='succeeded'
		)`, candidate.taskID, ref.ID, candidate.workspaceID,
			candidate.workspaceRevision, candidate.taskRevision).Scan(&exists)
		if err != nil {
			return fmt.Errorf("verify current candidate artifact evidence: %w", err)
		}
		if !exists {
			return domain.NewError(domain.CodeNotFound, "artifact is not an immutable file in the current candidate")
		}
	default:
		return domain.InvalidArgument("task_candidate_observation.evidence_ref", "Task candidate observation evidence reference is invalid")
	}
	return nil
}

func taskCandidateObservationPlanStepCoversRequirement(plan task.Plan, planStepID string,
	requirementID task.PlanVerificationRequirementID) bool {
	for _, step := range plan.Steps {
		if step.ID != planStepID || step.VerificationCheck == nil ||
			step.VerificationCheck.Basis != task.PlanVerificationCheckRequired {
			continue
		}
		for _, mappedID := range step.VerificationCheck.RequirementIDs {
			if mappedID == requirementID {
				return true
			}
		}
	}
	return false
}

type taskCandidateObservationPrevious struct {
	value         app.TaskCandidateObservation
	requestSHA256 string
}

func findTaskCandidateObservationByEvent(ctx context.Context, tx pgx.Tx, command app.TaskCandidateObservationCommand,
	candidate taskCandidateObservationCandidate) (taskCandidateObservationPrevious, bool, error) {
	var previous taskCandidateObservationPrevious
	var requirementID, observedResult, artifactID, stepID string
	err := tx.QueryRow(ctx, `SELECT id,task_id,owner_id,observer_id,client_installation_id,client_platform,
task_revision,plan_revision,requirement_id,requirement_manifest_sha256,workspace_id,workspace_revision,
workspace_manifest_sha256,client_event_id,client_build_identity,client_build_identity_status,surface,input_action,expected_postcondition,observed_result,
COALESCE(evidence_artifact_id,''),COALESCE(evidence_step_id,''),source_kind,observed_at,encode(request_sha256,'hex')
FROM task_candidate_observations WHERE task_id=$1 AND task_revision=$2 AND plan_revision=$3 AND requirement_id=$4
  AND client_installation_id=$5 AND client_event_id=$6 FOR SHARE`, command.Request.TaskID, command.Request.TaskRevision,
		command.Request.PlanRevision, string(command.Request.RequirementID), command.ClientInstallationID,
		command.Request.ClientEventID).Scan(&previous.value.ID, &previous.value.TaskID, &previous.value.OwnerID,
		&previous.value.ObserverID, &previous.value.ClientInstallationID, &previous.value.ClientPlatform,
		&previous.value.TaskRevision, &previous.value.PlanRevision, &requirementID,
		&previous.value.RequirementManifestSHA256, &previous.value.WorkspaceID, &previous.value.WorkspaceRevision,
		&previous.value.WorkspaceManifestSHA256, &previous.value.ClientEventID, &previous.value.ClientBuildIdentity,
		&previous.value.ClientBuildIdentityStatus, &previous.value.Surface,
		&previous.value.InputAction, &previous.value.ExpectedPostcondition, &observedResult, &artifactID, &stepID,
		&previous.value.Source, &previous.value.ObservedAt, &previous.requestSHA256)
	if errors.Is(err, pgx.ErrNoRows) {
		return taskCandidateObservationPrevious{}, false, nil
	}
	if err != nil {
		return taskCandidateObservationPrevious{}, false, fmt.Errorf("read prior Task candidate observation event: %w", err)
	}
	previous.value.RequirementID = task.PlanVerificationRequirementID(requirementID)
	previous.value.ObservedResult = app.TaskCandidateObservationResult(observedResult)
	if artifactID != "" {
		previous.value.EvidenceRef = app.TaskCandidateObservationEvidenceRef{Kind: app.TaskCandidateObservationEvidenceArtifact, ID: artifactID}
	} else {
		previous.value.EvidenceRef = app.TaskCandidateObservationEvidenceRef{Kind: app.TaskCandidateObservationEvidenceStep, ID: stepID}
	}
	if previous.value.OwnerID != candidate.ownerID || previous.value.ObserverID != command.ObserverID ||
		previous.value.RequirementManifestSHA256 != candidate.requirementManifestSHA256 ||
		previous.value.WorkspaceID != candidate.workspaceID || previous.value.WorkspaceRevision != candidate.workspaceRevision ||
		previous.value.WorkspaceManifestSHA256 != candidate.workspaceManifestSHA256 {
		return previous, true, nil
	}
	return previous, true, nil
}

func observationEvidenceID(ref app.TaskCandidateObservationEvidenceRef, kind app.TaskCandidateObservationEvidenceKind) any {
	if ref.Kind == kind {
		return ref.ID
	}
	return nil
}
