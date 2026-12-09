package postgres

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"
	"time"

	"morde-runtime/contract"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
	"morde/server/internal/domain/workspace"
	"morde/server/internal/store/postgres/sqlcgen"
)

func taskReplayOperationResultExpired(err error) bool {
	var value *domain.Error
	return errors.As(err, &value) && value.Code == domain.CodeInvalidState && value.Details["reason"] == "operation_result_expired"
}

func taskReplayOperationResultError(cause error) error {
	if taskReplayOperationResultExpired(cause) {
		return cause
	}
	err := domain.NewError(domain.CodeInternal, "stored Task operation result could not be authenticated")
	err.Err = cause
	return err
}

type taskValidationReplayTask struct {
	ownerID, initiatorID, conversationID, projectID, workspaceID, workspaceOwnerID, hostID, agentSessionID string
	inputRevision, checkpointRevision                                                                      pgtype.Int8
	contextDigest                                                                                          []byte
	currentRevision, desiredRevision, authVersion                                                          int64
}

type taskValidationReplayBinding struct {
	planStepID, executionKind, executionID, agentSessionID, callID, toolName  string
	taskRevision, planRevision, authorizationVersion                          int64
	requestDigest                                                             []byte
	createdAt                                                                 time.Time
	operationTaskRevision                                                     int64
	operationCallID, operationToolName, operationStatus, operationWorkspaceID string
	operationHostID, operationRuntimeInstanceID                               string
	operationRequestHash                                                      []byte
	operationBindingVersion, operationInputRevision, operationCheckpoint      int64
	operationRuntimeGeneration, operationControlVersion                       int64
	operationResult                                                           string
	stepTaskRevision, stepSequence                                            int64
	stepStatus, stepToolName, stepCallID, stepAgentSessionID                  string
	stepRequestDigest                                                         []byte
}

type taskValidationPairReplayOperation struct {
	row     taskValidationReplayBinding
	shell   taskValidationReplayShellResult
	receipt *taskValidationRegressionTestPairReceipt
}

type taskValidationReplayShellResult struct {
	ExitCode                      int                                      `json:"exit_code"`
	TimedOut                      bool                                     `json:"timed_out"`
	Stdout                        string                                   `json:"stdout"`
	Stderr                        string                                   `json:"stderr"`
	StdoutTruncated               bool                                     `json:"stdout_truncated"`
	StderrTruncated               bool                                     `json:"stderr_truncated"`
	TaskID                        string                                   `json:"task_id"`
	WorkspaceID                   string                                   `json:"workspace_id"`
	BindingVersion                int64                                    `json:"binding_version"`
	WorkspaceViewID               string                                   `json:"workspace_view_id"`
	WorkspaceCheckpointRevision   *int64                                   `json:"workspace_checkpoint_revision"`
	WorkspaceManifestSHA256Before string                                   `json:"workspace_manifest_sha256_before"`
	WorkspaceManifestSHA256After  string                                   `json:"workspace_manifest_sha256_after"`
	WorkspaceSnapshotSHA256Before string                                   `json:"workspace_snapshot_sha256_before"`
	WorkspaceSnapshotSHA256After  string                                   `json:"workspace_snapshot_sha256_after"`
	VerificationCheck             *app.TaskValidationCheckExecutionReceipt `json:"verification_check,omitempty"`
	CoverageReceipt               *app.TaskValidationRunnerCoverageReceipt `json:"coverage_receipt,omitempty"`
	ProjectGateReceipt            *contract.ProjectGateReceipt             `json:"project_gate_receipt,omitempty"`
	RegressionTestPairReceipt     *taskValidationRegressionTestPairReceipt `json:"-"`
}

type taskValidationRegressionOverlayFile struct {
	Path      string            `json:"path"`
	Package   string            `json:"package"`
	Kind      string            `json:"kind"`
	SizeBytes int64             `json:"size_bytes"`
	Mode      uint32            `json:"mode"`
	SHA256    string            `json:"sha256"`
	Chunks    []workspace.Chunk `json:"chunks"`
}

type taskValidationRegressionTestPairReceipt struct {
	Version                     int                                      `json:"version"`
	PairingReceiptSHA256        string                                   `json:"pairing_receipt_sha256"`
	PackageSelector             string                                   `json:"package_selector"`
	TestSelector                string                                   `json:"test_selector"`
	TargetTestName              string                                   `json:"target_test_name"`
	TargetTestPath              string                                   `json:"target_test_path"`
	TestDefinitionSHA256        string                                   `json:"test_definition_sha256"`
	OverlaySHA256               string                                   `json:"overlay_sha256"`
	OverlayFiles                []taskValidationRegressionOverlayFile    `json:"overlay_files"`
	BaselineViewID              string                                   `json:"baseline_view_id"`
	BaselineCheckpointRevision  int64                                    `json:"baseline_checkpoint_revision"`
	BaselineSnapshotSHA256      string                                   `json:"baseline_snapshot_sha256"`
	BaselineRunner              *app.TaskValidationRunnerCoverageReceipt `json:"baseline_runner"`
	CandidateViewID             string                                   `json:"candidate_view_id"`
	CandidateCheckpointRevision int64                                    `json:"candidate_checkpoint_revision"`
	CandidateSnapshotSHA256     string                                   `json:"candidate_snapshot_sha256"`
	CandidateRunner             *app.TaskValidationRunnerCoverageReceipt `json:"candidate_runner"`
}

// ReadTaskValidationReplayEvidence returns the typed-check facts for the
// active review claim. The review completion transaction reads the same
// durable sources again before setting the H07 server verdict.
func (s *Store) ReadTaskValidationReplayEvidence(ctx context.Context,
	claim app.TaskValidationReviewClaim) (*app.TaskValidationReplayEvidence, error) {
	if ctx == nil || !app.ValidTaskValidationReviewClaim(claim) {
		return nil, domain.InvalidArgument("task_validation_review_claim", "Task validation review claim is invalid")
	}
	current, err := s.IsCurrentTaskValidationReviewClaim(ctx, claim)
	if err != nil {
		return nil, err
	}
	if !current {
		return nil, domain.NewError(domain.CodeConflict, "Task validation review claim is no longer current")
	}
	var evidence *app.TaskValidationReplayEvidence
	err = s.WithTx(ctx, func(tx pgx.Tx) error {
		plan, err := latestTaskPlan(ctx, tx, claim.TaskID, claim.TaskRevision)
		if err != nil {
			return err
		}
		if plan == nil || plan.FixPlan == nil {
			evidence = nil
			return nil
		}
		current, err := readTaskValidationReplayTask(ctx, tx, claim)
		if err != nil {
			return err
		}
		evidence, err = s.loadTaskValidationPlanCheckReplay(ctx, tx, claim, *plan, current, nil)
		return err
	})
	if err != nil {
		return nil, err
	}
	return evidence, nil
}

func readTaskValidationReplayTask(ctx context.Context, tx pgx.Tx, claim app.TaskValidationReviewClaim) (taskValidationReplayTask, error) {
	var current taskValidationReplayTask
	err := tx.QueryRow(ctx, `SELECT owner_id,initiator_id,conversation_id,COALESCE(project_id,''),COALESCE(workspace_id,''),
COALESCE(workspace_owner_id,owner_id),COALESCE(host_id,''),COALESCE(agent_session_id,''),input_revision,workspace_checkpoint_revision,COALESCE(context_digest,''::bytea),
current_revision,desired_revision,auth_version
FROM tasks WHERE id=$1`, claim.TaskID).Scan(&current.ownerID, &current.initiatorID, &current.conversationID,
		&current.projectID, &current.workspaceID, &current.workspaceOwnerID, &current.hostID, &current.agentSessionID,
		&current.inputRevision, &current.checkpointRevision, &current.contextDigest, &current.currentRevision,
		&current.desiredRevision, &current.authVersion)
	if errors.Is(err, pgx.ErrNoRows) {
		return taskValidationReplayTask{}, missingTaskError()
	}
	if err != nil {
		return taskValidationReplayTask{}, fmt.Errorf("read Task Workspace identity for H07: %w", err)
	}
	if current.ownerID != claim.OwnerID || current.initiatorID != claim.InitiatorID || current.conversationID != claim.ConversationID ||
		current.currentRevision != claim.TaskRevision || current.desiredRevision != claim.TaskRevision {
		return taskValidationReplayTask{}, domain.NewError(domain.CodeConflict, "Task validation review result is no longer current")
	}
	return current, nil
}

func (s *Store) loadTaskValidationPlanCheckReplay(ctx context.Context, tx pgx.Tx, claim app.TaskValidationReviewClaim,
	plan task.Plan, current taskValidationReplayTask, finalProofs ...*app.TaskValidationFinalWorkspaceSnapshotProof) (*app.TaskValidationReplayEvidence, error) {
	return s.loadTaskPlanCheckReplay(ctx, tx, claim, plan, current, false, nil, finalProofs...)
}

// loadTaskPlanCheckReplay can also derive node-level check facts for non-fix
// plans. Final Task review continues to use the original fix-only wrapper.
func (s *Store) loadTaskPlanCheckReplay(ctx context.Context, tx pgx.Tx, claim app.TaskValidationReviewClaim,
	plan task.Plan, current taskValidationReplayTask, nodeLevel bool,
	history *[]app.TaskValidationReplayCheckEvidence,
	finalProofs ...*app.TaskValidationFinalWorkspaceSnapshotProof) (*app.TaskValidationReplayEvidence, error) {
	var finalProof *app.TaskValidationFinalWorkspaceSnapshotProof
	if len(finalProofs) > 0 {
		finalProof = finalProofs[0]
	}
	evidence := app.PendingTaskValidationReplayEvidence(&plan)
	if nodeLevel {
		evidence = app.PendingTaskPlanStepReplayEvidence(&plan)
	}
	if evidence == nil {
		return nil, nil
	}
	issueBaseline, err := s.readTaskValidationIssueBaselineReplay(ctx, tx, claim, current)
	if err != nil {
		return nil, err
	}
	evidence.IssueBaseline = issueBaseline
	requirementSetVerified, err := taskValidationRequirementSetVerified(ctx, tx, claim, current, plan)
	if err != nil {
		return nil, err
	}
	evidence.RequirementSetVerified = requirementSetVerified
	candidate, err := taskValidationCandidateForReplay(ctx, tx, claim, current)
	if err != nil {
		return nil, err
	}
	if err := appendTaskValidationClientObservations(ctx, tx, claim, current, plan, evidence); err != nil {
		return nil, err
	}
	checkIDs := make([]string, 0, len(plan.Steps))
	for _, step := range plan.Steps {
		if step.VerificationCheck != nil {
			checkIDs = append(checkIDs, step.ID)
		}
	}
	if len(checkIDs) == 0 {
		evidence.State = app.EvaluateTaskValidationPlanReplay(plan, evidence)
		return evidence, nil
	}
	if current.workspaceID == "" || !current.inputRevision.Valid || !current.checkpointRevision.Valid ||
		current.checkpointRevision.Int64 < current.inputRevision.Int64 || current.authVersion < 1 {
		evidence.State = app.TaskValidationReplayPending
		return evidence, nil
	}
	rows, err := tx.Query(ctx, `SELECT b.plan_step_id,b.execution_kind,b.execution_id,b.agent_session_id,b.call_id,b.tool_name,
b.task_revision,b.plan_revision,b.request_digest,b.authorization_version,b.created_at,
COALESCE(op.task_revision,-1),COALESCE(op.call_id,''),COALESCE(op.tool_name,''),COALESCE(op.status,''),
COALESCE(op.request_hash,''::bytea),COALESCE(op.workspace_id,''),COALESCE(op.host_id,''),
COALESCE(op.runtime_generation,0),COALESCE(op.runtime_instance_id,''),COALESCE(op.control_version,-1),
COALESCE(op.binding_version,0),
COALESCE(op.input_revision,-1),COALESCE(op.workspace_checkpoint_revision,-1),
COALESCE(op.id,''),COALESCE(op.operation_key,''),COALESCE(op.result,''),COALESCE(op.result_format,'legacy'),
op.result_ciphertext,op.result_sha256,
COALESCE(step.task_revision,-1),COALESCE(step.sequence,0),COALESCE(step.status,''),COALESCE(step.tool_name,''),
COALESCE(step.tool_call_key,''),COALESCE(step.agent_session_id,''),COALESCE(step.request_digest,''::bytea)
FROM task_plan_step_execution_bindings b
LEFT JOIN task_operations op ON b.execution_kind='operation' AND op.id=b.execution_id AND op.task_id=b.task_id
LEFT JOIN task_steps step ON step.task_id=b.task_id AND step.agent_session_id=b.agent_session_id
 AND step.task_revision=b.task_revision AND step.tool_call_key=b.call_id AND step.tool_name=b.tool_name
WHERE b.owner_id=$1 AND b.task_id=$2 AND b.task_revision=$3 AND b.plan_revision=$4 AND b.plan_step_id=ANY($5::text[])
ORDER BY b.created_at,COALESCE(step.sequence,0)`, claim.OwnerID, claim.TaskID, claim.TaskRevision, plan.Revision, checkIDs)
	if err != nil {
		return nil, fmt.Errorf("read H07 plan-check execution bindings: %w", err)
	}
	defer rows.Close()
	latest := make(map[string]app.TaskValidationReplayCheckEvidence, len(checkIDs))
	latestSequence := make(map[string]int64, len(checkIDs))
	latestCreated := make(map[string]time.Time, len(checkIDs))
	pairCheckID, _, pairRequirementID, pairCheckUnique := taskValidationRequiredRegressionCheck(plan)
	pairOperations := make(map[string]taskValidationPairReplayOperation)
	for rows.Next() {
		var row taskValidationReplayBinding
		var operationID, operationKey string
		var envelope operationResultEnvelope
		if err := rows.Scan(&row.planStepID, &row.executionKind, &row.executionID, &row.agentSessionID, &row.callID,
			&row.toolName, &row.taskRevision, &row.planRevision, &row.requestDigest, &row.authorizationVersion, &row.createdAt,
			&row.operationTaskRevision, &row.operationCallID, &row.operationToolName, &row.operationStatus,
			&row.operationRequestHash, &row.operationWorkspaceID, &row.operationHostID,
			&row.operationRuntimeGeneration, &row.operationRuntimeInstanceID, &row.operationControlVersion,
			&row.operationBindingVersion,
			&row.operationInputRevision, &row.operationCheckpoint, &operationID, &operationKey,
			&envelope.Legacy, &envelope.Format, &envelope.Ciphertext, &envelope.SHA256,
			&row.stepTaskRevision, &row.stepSequence, &row.stepStatus, &row.stepToolName, &row.stepCallID,
			&row.stepAgentSessionID, &row.stepRequestDigest); err != nil {
			return nil, fmt.Errorf("scan H07 plan-check execution binding: %w", err)
		}
		if operationID != "" {
			identity := operationResultIdentity{Kind: operationResultKindHost, OwnerID: current.ownerID,
				TaskID: claim.TaskID, OperationID: operationID, OperationKey: operationKey, RequestHash: row.operationRequestHash}
			row.operationResult, err = s.decodeOperationResult(identity, envelope)
			if err != nil {
				return nil, taskReplayOperationResultError(err)
			}
		}
		if pairCheckUnique && row.planStepID == pairCheckID {
			if shell, ok := taskValidationReplayShellResultFromJSON(row.operationResult); ok &&
				shell.RegressionTestPairReceipt != nil && row.executionKind == "operation" {
				pairOperations[row.executionID] = taskValidationPairReplayOperation{
					row: row, shell: shell, receipt: shell.RegressionTestPairReceipt,
				}
			}
		}
		if taskValidationReplayResultIsPinnedBaselineView(row, issueBaseline, current, claim.TaskID) {
			// A later historical overlay/baseline runner remains source evidence;
			// it cannot replace the candidate operation used for H07.
			continue
		}
		checkCurrent := current
		candidateCheckpoint := candidate != nil && (row.operationCheckpoint == candidate.published.BaseRevision ||
			row.operationCheckpoint == candidate.published.WorkspaceRevision)
		if candidateCheckpoint {
			checkCurrent.checkpointRevision.Int64 = row.operationCheckpoint
		} else if candidate != nil && row.executionKind == "operation" && row.operationTaskRevision == claim.TaskRevision &&
			row.operationWorkspaceID == current.workspaceID && row.operationCheckpoint >= 0 {
			// This operation belongs to another Workspace revision, not the
			// current candidate or the base used for its last publication.
			continue
		}
		fact := replayCheckFactFromBinding(claim, plan, checkCurrent, row)
		if history != nil {
			historical := fact
			// A failed check can precede a repair that advances the Workspace.
			// Authenticate it against its own recorded checkpoint, but never use
			// that old checkpoint as the current passing check.
			if row.operationCheckpoint >= current.inputRevision.Int64 &&
				row.operationCheckpoint < current.checkpointRevision.Int64 {
				oldCurrent := current
				oldCurrent.checkpointRevision.Int64 = row.operationCheckpoint
				historical = replayCheckFactFromBinding(claim, plan, oldCurrent, row)
			}
			*history = append(*history, historical)
		}
		if candidateCheckpoint && (fact.Status == app.TaskValidationReplayPass || fact.Status == app.TaskValidationReplayFail) {
			if fact.WorkspaceSnapshotSHA256Before == fact.WorkspaceSnapshotSHA256After &&
				fact.WorkspaceSnapshotSHA256After != candidate.snapshot {
				// Authenticated runs on other snapshots remain historical evidence.
				continue
			}
			fact.CandidatePublicationVerified = fact.WorkspaceSnapshotSHA256Before == candidate.snapshot &&
				fact.WorkspaceSnapshotSHA256After == candidate.snapshot
			if fact.CandidatePublicationVerified && (fact.Kind == task.PlanVerificationCheckBuild || fact.Kind == task.PlanVerificationCheckTypecheck) {
				shell, ok := taskValidationReplayShellResultFromJSON(row.operationResult)
				if !ok || !taskValidationProjectGateMatchesCandidate(taskValidationProjectGateReceipt(shell), candidate.files) {
					fact.Status = app.TaskValidationReplayPending
					fact.ActualCoverageVerified = false
				}
			}
		}
		_, exists := latest[row.planStepID]
		if exists {
			previousSequence := latestSequence[row.planStepID]
			previousCreated := latestCreated[row.planStepID]
			newer := fact.RunSequence > previousSequence ||
				(fact.RunSequence == previousSequence && row.createdAt.After(previousCreated)) ||
				(fact.RunSequence == 0 && row.createdAt.After(previousCreated))
			if !newer {
				continue
			}
		}
		latest[row.planStepID] = fact
		latestSequence[row.planStepID] = fact.RunSequence
		latestCreated[row.planStepID] = row.createdAt
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate H07 plan-check execution bindings: %w", err)
	}
	for index := range evidence.Checks {
		_, check := replayPlanStep(plan, evidence.Checks[index].CheckID)
		verified := check != nil && check.Basis == task.PlanVerificationCheckRiskSelected
		if check != nil {
			var err error
			verified, err = taskValidationPlanCheckRequirementSourcesVerified(ctx, tx, claim, current, plan, *check)
			if err != nil {
				return nil, err
			}
		}
		if checkFact, exists := latest[evidence.Checks[index].CheckID]; exists {
			evidence.Checks[index] = checkFact
		}
		evidence.Checks[index].RequirementSourceVerified = verified
	}
	if pairCheckUnique {
		for index := range evidence.Checks {
			if evidence.Checks[index].CheckID == pairCheckID {
				evidence.Checks[index].RegressionPairState = app.TaskValidationRedGreenPairPending
				break
			}
		}
	}
	if finalProof != nil && candidate != nil && finalProof.SnapshotSHA256 == candidate.snapshot {
		hostFence, err := readTaskValidationReplayHostFence(ctx, tx, current.hostID)
		if err != nil {
			return nil, err
		}
		baseline := app.TaskValidationReplaySnapshotBaseline{
			OwnerID: current.ownerID, InitiatorID: current.initiatorID, ConversationID: current.conversationID,
			TaskID: claim.TaskID, TaskRevision: current.currentRevision, HostID: current.hostID,
			HostRuntimeGeneration: hostFence.runtimeGeneration, HostRuntimeInstanceID: hostFence.runtimeInstanceID,
			HostControlVersion: hostFence.controlVersion, HostState: hostFence.state, HostControlState: hostFence.controlState,
			WorkspaceID: current.workspaceID, InputRevision: current.inputRevision.Int64,
			WorkspaceCheckpointRevision: current.checkpointRevision.Int64,
			InputManifestSHA256:         hex.EncodeToString(current.contextDigest),
		}
		if app.TaskValidationFinalWorkspaceSnapshotProofMatchesBaseline(claim, baseline, finalProof) {
			evidence.FinalWorkspaceSnapshotProof = finalProof
			evidence.FinalWorkspaceSnapshotVerified = app.TaskValidationFinalWorkspaceSnapshotProofMatchesChecks(finalProof, evidence.Checks)
			for index := range evidence.Checks {
				runner := evidence.Checks[index].RegressionRunnerEvidence
				if runner != nil && evidence.Checks[index].Status == app.TaskValidationReplayPass &&
					runner.WorkspaceSnapshotSHA256 == finalProof.SnapshotSHA256 {
					runner.FinalCandidateSnapshotVerified = true
				}
			}
		}
	}
	if pairCheckUnique && taskValidationIssueBaselinePairIdentity(issueBaseline, current) {
		for index := range evidence.Checks {
			checkFact := &evidence.Checks[index]
			if checkFact.CheckID != pairCheckID || !checkFact.RequirementSourceVerified ||
				checkFact.Status != app.TaskValidationReplayPass || !checkFact.ActualCoverageVerified ||
				checkFact.RegressionRunnerEvidence == nil || !checkFact.RegressionRunnerEvidence.FinalCandidateSnapshotVerified ||
				!taskValidationCandidateRunnerMatchesFinalProof(*checkFact, current, finalProof) {
				continue
			}
			operation, exists := pairOperations[checkFact.OperationID]
			if !exists {
				break
			}
			baselineSummary, state, valid, err := s.taskValidationRegressionPairReplay(ctx, tx, claim, plan, *checkFact,
				operation, issueBaseline, current, finalProof, pairRequirementID)
			if err != nil {
				return nil, err
			}
			if valid {
				checkFact.RegressionBaselineRunnerEvidence = baselineSummary
				checkFact.RegressionPairState = state
			}
			break
		}
	}
	evidence.State = app.EvaluateTaskValidationPlanReplay(plan, evidence)
	return evidence, nil
}

func taskValidationRequirementSetVerified(ctx context.Context, tx pgx.Tx, claim app.TaskValidationReviewClaim,
	current taskValidationReplayTask, plan task.Plan) (bool, error) {
	manifest := plan.RequirementManifest
	if manifest == nil || plan.Validate() != nil {
		return false, nil
	}
	digest, err := plan.RequirementManifestDigest()
	if err != nil || !validTaskRequirementConfirmationDigest(digest) || digest != manifest.Digest {
		return false, nil
	}
	// A reviewer may have loaded the old plan before a newer plan commit.
	// Find the latest event first; selecting by the reviewer's revision would
	// let its old attestation count as a current requirement-set fact.
	latest, eventSequence, err := latestTaskPlanWithSequence(ctx, tx, claim.TaskID, claim.TaskRevision)
	if err != nil {
		return false, err
	}
	if latest == nil || latest.Revision != plan.Revision || latest.RequirementManifest == nil ||
		latest.RequirementManifest.Digest != digest {
		return false, nil
	}
	taskRow, err := sqlcgen.New(tx).GetTask(ctx, sqlcgen.GetTaskParams{ID: claim.TaskID, OwnerID: claim.OwnerID})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read current Task authorization for H07 requirement attestation: %w", err)
	}
	if taskRow.CurrentRevision != claim.TaskRevision || taskRow.DesiredRevision != claim.TaskRevision ||
		taskRow.AuthVersion != current.authVersion {
		return false, nil
	}
	authorized, err := requireCurrentTaskAuthorization(ctx, tx, taskRow)
	if err != nil || !authorized {
		return false, err
	}
	confirmation, found, err := readTaskRequirementManifestConfirmationForPlan(ctx, tx, claim.OwnerID, claim.TaskID,
		claim.TaskRevision, plan.Revision, eventSequence, current.authVersion, digest)
	if err != nil || !found || !confirmation.RequirementsCompleteAttested {
		return false, err
	}
	seenRequirements := make(map[task.PlanVerificationRequirementID]struct{}, len(manifest.Obligations))
	for _, obligation := range manifest.Obligations {
		if obligation.ID == "" {
			return false, nil
		}
		if _, exists := seenRequirements[obligation.ID]; exists {
			return false, nil
		}
		seenRequirements[obligation.ID] = struct{}{}
		verified, err := taskValidationRequirementSourceVerified(ctx, tx, claim, current, obligation.Source)
		if err != nil || !verified {
			return false, err
		}
	}
	mappedRequirements := make(map[task.PlanVerificationRequirementID]struct{}, len(seenRequirements))
	for _, step := range plan.Steps {
		check := step.VerificationCheck
		if check == nil || check.Basis != task.PlanVerificationCheckRequired {
			continue
		}
		for _, id := range check.RequirementIDs {
			if _, exists := seenRequirements[id]; !exists {
				return false, nil
			}
			mappedRequirements[id] = struct{}{}
		}
	}
	if len(mappedRequirements) != len(seenRequirements) {
		return false, nil
	}
	return true, nil
}

type taskValidationReplayHostFence struct {
	state, controlState, runtimeInstanceID string
	runtimeGeneration, controlVersion      int64
}

func readTaskValidationReplayHostFence(ctx context.Context, tx pgx.Tx, hostID string) (taskValidationReplayHostFence, error) {
	var fence taskValidationReplayHostFence
	if !domain.ValidHostID(hostID) {
		return fence, nil
	}
	err := tx.QueryRow(ctx, `SELECT state,control_state,runtime_generation,COALESCE(runtime_instance_id,''),control_version
FROM hosts WHERE id=$1 FOR SHARE`, hostID).Scan(&fence.state, &fence.controlState,
		&fence.runtimeGeneration, &fence.runtimeInstanceID, &fence.controlVersion)
	if errors.Is(err, pgx.ErrNoRows) {
		return taskValidationReplayHostFence{}, nil
	}
	if err != nil {
		return taskValidationReplayHostFence{}, fmt.Errorf("read current Host fence for H07 proof: %w", err)
	}
	return fence, nil
}

func replayCheckFactFromBinding(claim app.TaskValidationReviewClaim, plan task.Plan,
	current taskValidationReplayTask, row taskValidationReplayBinding) app.TaskValidationReplayCheckEvidence {
	step, check := replayPlanStep(plan, row.planStepID)
	fact := app.TaskValidationReplayCheckEvidence{CheckID: row.planStepID, Status: app.TaskValidationReplayPending,
		TaskID: claim.TaskID, TaskRevision: claim.TaskRevision, PlanRevision: plan.Revision,
		OperationID: row.executionID, CallID: row.callID, RunSequence: row.stepSequence,
		Kind: checkKind(check), Basis: checkBasis(check), ScopeMode: checkScopeMode(check),
		WorkingDirectory: checkWorkingDirectory(check),
		CoveragePaths:    checkCoverage(check), Selectors: checkSelectors(check), RequirementIDs: checkRequirementIDs(check),
		RequirementSource: checkRequirementSource(check)}
	if row.planStepID == "" || step.ID != row.planStepID || check == nil {
		return fact
	}
	if check.Basis == task.PlanVerificationCheckRiskSelected {
		fact.RequirementSourceVerified = true
	}
	if row.executionKind != "operation" || row.executionID == "" || row.agentSessionID == "" || row.callID == "" ||
		row.toolName != "shell_exec" || row.taskRevision != claim.TaskRevision || row.planRevision != plan.Revision ||
		row.authorizationVersion != current.authVersion || len(row.requestDigest) != sha256.Size ||
		row.operationTaskRevision != claim.TaskRevision || row.operationCallID != row.callID ||
		row.operationToolName != row.toolName || !bytes.Equal(row.requestDigest, row.operationRequestHash) ||
		row.operationWorkspaceID != current.workspaceID || row.operationHostID != current.hostID ||
		row.operationRuntimeGeneration < 1 || row.operationRuntimeInstanceID == "" || row.operationControlVersion < 0 ||
		row.operationBindingVersion < 1 ||
		row.operationInputRevision != current.inputRevision.Int64 || row.operationCheckpoint != current.checkpointRevision.Int64 ||
		row.stepTaskRevision != claim.TaskRevision || row.stepSequence < 1 || row.stepToolName != row.toolName ||
		row.stepCallID != row.callID || row.stepAgentSessionID != row.agentSessionID ||
		!bytes.Equal(row.stepRequestDigest, row.requestDigest) || len(row.operationResult) == 0 || len(row.operationResult) > app.MaxTaskValidationReviewReportBytes*16 {
		return fact
	}
	shell, shellOK := taskValidationReplayShellResultFromJSON(row.operationResult)
	if !shellOK || shell.ExitCode < 0 || shell.ExitCode > 255 || shell.VerificationCheck == nil ||
		shell.TaskID != claim.TaskID || shell.WorkspaceID != current.workspaceID || shell.BindingVersion != row.operationBindingVersion ||
		shell.WorkspaceCheckpointRevision == nil || *shell.WorkspaceCheckpointRevision != row.operationCheckpoint ||
		!validReplayWorkspaceViewID(shell.WorkspaceViewID) ||
		(shell.WorkspaceManifestSHA256Before != "" && !validReplayDigest(shell.WorkspaceManifestSHA256Before)) ||
		(shell.WorkspaceManifestSHA256After != "" && !validReplayDigest(shell.WorkspaceManifestSHA256After)) ||
		!validReplayDigest(shell.WorkspaceSnapshotSHA256Before) ||
		!validReplayDigest(shell.WorkspaceSnapshotSHA256After) {
		return fact
	}
	commandSHA256, checkSHA256, coverageSHA256, ok := replayPlanCheckDigests(*check)
	proof := shell.VerificationCheck
	if !ok || proof.Version != 2 || proof.TaskRevision != claim.TaskRevision || proof.PlanRevision != plan.Revision ||
		proof.CheckID != row.planStepID || proof.Kind != string(check.Kind) || proof.Basis != string(check.Basis) ||
		proof.CommandSHA256 != commandSHA256 || proof.CheckSHA256 != checkSHA256 || proof.CoverageSHA256 != coverageSHA256 ||
		proof.RequestSHA256 != hex.EncodeToString(row.requestDigest) ||
		(row.operationStatus != "succeeded" && row.operationStatus != "failed") ||
		(row.operationStatus == "succeeded" && row.stepStatus != "succeeded") ||
		(row.operationStatus == "failed" && row.stepStatus != "failed") {
		return fact
	}
	fact.RequestSHA256 = proof.RequestSHA256
	fact.CommandSHA256, fact.CheckSHA256, fact.CoverageSHA256 = proof.CommandSHA256, proof.CheckSHA256, proof.CoverageSHA256
	fact.ExitCode, fact.TimedOut = shell.ExitCode, shell.TimedOut
	fact.WorkspaceID, fact.WorkspaceBindingVersion = shell.WorkspaceID, shell.BindingVersion
	fact.WorkspaceCheckpointRevision, fact.WorkspaceViewID = *shell.WorkspaceCheckpointRevision, shell.WorkspaceViewID
	fact.WorkspaceManifestSHA256Before, fact.WorkspaceManifestSHA256After = shell.WorkspaceManifestSHA256Before, shell.WorkspaceManifestSHA256After
	fact.WorkspaceSnapshotSHA256Before, fact.WorkspaceSnapshotSHA256After = shell.WorkspaceSnapshotSHA256Before, shell.WorkspaceSnapshotSHA256After
	fact.HostID, fact.HostRuntimeGeneration, fact.HostRuntimeInstanceID = row.operationHostID, row.operationRuntimeGeneration, row.operationRuntimeInstanceID
	fact.HostControlVersion, fact.InputRevision = row.operationControlVersion, row.operationInputRevision
	if len(current.contextDigest) == sha256.Size {
		fact.InputManifestSHA256 = hex.EncodeToString(current.contextDigest)
	}
	projectGate := validTaskValidationProjectGateReceipt(taskValidationProjectGateReceipt(shell), *check, claim, current, row, shell)
	if row.operationStatus == "failed" && (shell.ExitCode != 0 || shell.TimedOut) {
		// A build, typecheck, or lint preflight can fail before the checker runs.
		// Only the structured runner receipt distinguishes that from a real
		// failed check; unsupported or incomplete evidence remains pending.
		if !replayCheckRequiresProjectGate(check.Kind) || projectGate {
			fact.Status = app.TaskValidationReplayFail
		}
	} else if row.operationStatus == "succeeded" && shell.ExitCode == 0 && !shell.TimedOut {
		if !replayCheckRequiresProjectGate(check.Kind) || projectGate {
			fact.Status = app.TaskValidationReplayPass
			fact.ActualCoverageVerified = projectGate || validTaskValidationRunnerCoverageReceipt(
				shell.CoverageReceipt, *check, claim, current, row, shell)
		}
	}
	coverageReceipt := taskValidationReplayCoverageReceipt(shell)
	if validTaskValidationRegressionRunnerReceipt(coverageReceipt, *check, claim, current, row, shell) {
		fact.RegressionRunnerEvidence = &app.TaskValidationRegressionRunnerEvidence{
			OperationID: coverageReceipt.OperationID, TestDefinitionSHA256: coverageReceipt.TestDefinitionSHA256,
			EnvironmentSHA256: coverageReceipt.EnvironmentSHA256, ToolchainSHA256: coverageReceipt.ToolchainSHA256,
			WorkspaceID: coverageReceipt.WorkspaceID, WorkspaceBindingVersion: coverageReceipt.BindingVersion,
			WorkspaceCheckpointRevision: *coverageReceipt.WorkspaceCheckpointRevision,
			WorkspaceViewID:             coverageReceipt.WorkspaceViewID,
			WorkspaceSnapshotSHA256:     coverageReceipt.WorkspaceSnapshotSHA256After,
			DiscoveredTestCount:         coverageReceipt.DiscoveredTestInventoryCount,
			ExecutedTestCount:           coverageReceipt.ExecutedTestInventoryCount,
			PassedTestEventCount:        coverageReceipt.PassedTestCount,
			FailedTestEventCount:        coverageReceipt.FailedTestCount,
			SkippedTestEventCount:       coverageReceipt.SkippedTestCount,
			PassedTestRootCount:         coverageReceipt.PassedTestRootCount,
			FailedTestRootCount:         coverageReceipt.FailedTestRootCount,
			SkippedTestRootCount:        coverageReceipt.SkippedTestRootCount,
			FailureSignatureSHA256:      coverageReceipt.FailureSignatureSHA256,
			ExitCode:                    shell.ExitCode, ParserComplete: coverageReceipt.ParserComplete,
		}
	}
	return fact
}

func replayCheckRequiresProjectGate(kind task.PlanVerificationCheckKind) bool {
	return kind == task.PlanVerificationCheckBuild || kind == task.PlanVerificationCheckTypecheck ||
		kind == task.PlanVerificationCheckLint
}

func taskValidationReplayShellResultFromJSON(raw string) (taskValidationReplayShellResult, bool) {
	var shell taskValidationReplayShellResult
	if len(raw) == 0 || len(raw) > app.MaxTaskValidationReviewReportBytes*16 {
		return taskValidationReplayShellResult{}, false
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal([]byte(raw), &fields) != nil || fields == nil {
		return taskValidationReplayShellResult{}, false
	}
	pairRaw := fields["regression_test_pair_receipt"]
	delete(fields, "regression_test_pair_receipt")
	baseRaw, err := json.Marshal(fields)
	if err != nil {
		return taskValidationReplayShellResult{}, false
	}
	decoder := json.NewDecoder(bytes.NewReader(baseRaw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&shell) != nil || decoder.Decode(new(any)) != io.EOF {
		return taskValidationReplayShellResult{}, false
	}
	if len(pairRaw) > 0 && !bytes.Equal(bytes.TrimSpace(pairRaw), []byte("null")) {
		var pair taskValidationRegressionTestPairReceipt
		pairDecoder := json.NewDecoder(bytes.NewReader(pairRaw))
		pairDecoder.DisallowUnknownFields()
		if pairDecoder.Decode(&pair) == nil && pairDecoder.Decode(new(any)) == io.EOF {
			shell.RegressionTestPairReceipt = &pair
		}
	}
	return shell, true
}

func taskValidationRequiredRegressionCheck(plan task.Plan) (string, *task.PlanVerificationCheck, task.PlanVerificationRequirementID, bool) {
	if plan.Validate() != nil {
		return "", nil, "", false
	}
	var stepID string
	var selected *task.PlanVerificationCheck
	for _, step := range plan.Steps {
		check := step.VerificationCheck
		if check == nil || check.Kind != task.PlanVerificationCheckTest || check.Basis != task.PlanVerificationCheckRequired {
			continue
		}
		if selected != nil || len(check.RequirementIDs) != 1 || !validPlanRequirementID(string(check.RequirementIDs[0])) {
			return "", nil, "", false
		}
		stepID = step.ID
		copyOfCheck := *check
		selected = &copyOfCheck
	}
	if selected == nil {
		return "", nil, "", false
	}
	return stepID, selected, selected.RequirementIDs[0], true
}

func validPlanRequirementID(value string) bool {
	if len(value) != 67 || !strings.HasPrefix(value, "rq_") || !validReplayDigest(value[3:]) {
		return false
	}
	return true
}

func validTaskValidationReplayIdentifier(value string, maxBytes int) bool {
	if value == "" || len(value) > maxBytes || strings.TrimSpace(value) != value {
		return false
	}
	for _, character := range value {
		if character < 0x21 || character > 0x7e {
			return false
		}
	}
	return true
}

func taskValidationIssueBaselinePairIdentity(baseline *app.TaskValidationIssueBaselineReplayEvidence,
	current taskValidationReplayTask) bool {
	return baseline != nil && baseline.State == app.TaskValidationIssueBaselineReplayCurrent &&
		baseline.StoreCurrent && baseline.SourceContentVerified && baseline.BaselineViewPinned && baseline.ReceiptCount == 1 &&
		domain.ValidWorkspaceID(baseline.WorkspaceID) && baseline.WorkspaceID == current.workspaceID &&
		baseline.WorkspaceBindingVersion > 0 && current.inputRevision.Valid && current.checkpointRevision.Valid &&
		baseline.InputRevision == current.inputRevision.Int64 && baseline.CheckpointRevision == baseline.InputRevision &&
		baseline.CheckpointRevision <= current.checkpointRevision.Int64 && len(current.contextDigest) == sha256.Size &&
		validReplayDigest(baseline.InputManifestSHA256) && baseline.InputManifestSHA256 == hex.EncodeToString(current.contextDigest) &&
		validReplayGitSHA1(baseline.CommitSHA) && validReplayGitSHA1(baseline.RootTreeSHA) &&
		validReplayDigest(baseline.ReceiptSHA256) && validReplayDigest(baseline.PairingReceiptSHA256) &&
		validReplayWorkspaceViewID(baseline.BaselineSourceViewID) &&
		validReplayDigest(baseline.BaselineSourceSHA256) && validReplayWorkspaceViewID(baseline.BaselineViewID) &&
		baseline.BaselineViewID != baseline.BaselineSourceViewID && validReplayDigest(baseline.BaselineViewSHA256)
}

func taskValidationReplayResultIsPinnedBaselineView(row taskValidationReplayBinding,
	baseline *app.TaskValidationIssueBaselineReplayEvidence, current taskValidationReplayTask, taskID string) bool {
	// Exclude operations run in the pinned baseline view from H07 latest-check
	// selection even when the B01 source-content revalidation fails. Pairing
	// trust is checked separately; otherwise an invalid baseline run could
	// replace or downgrade the candidate's current-view proof.
	if baseline == nil || !validReplayWorkspaceViewID(baseline.BaselineViewID) ||
		!domain.ValidWorkspaceID(baseline.WorkspaceID) || baseline.WorkspaceID != current.workspaceID ||
		baseline.WorkspaceBindingVersion < 1 || !current.inputRevision.Valid ||
		baseline.InputRevision != current.inputRevision.Int64 || baseline.CheckpointRevision != baseline.InputRevision ||
		row.executionKind != "operation" || row.operationTaskRevision != current.currentRevision ||
		row.operationWorkspaceID != baseline.WorkspaceID || row.operationBindingVersion != baseline.WorkspaceBindingVersion ||
		row.operationInputRevision != baseline.InputRevision || row.operationCheckpoint != baseline.CheckpointRevision {
		return false
	}
	var identity struct {
		TaskID                      string `json:"task_id"`
		WorkspaceID                 string `json:"workspace_id"`
		BindingVersion              int64  `json:"binding_version"`
		WorkspaceViewID             string `json:"workspace_view_id"`
		WorkspaceCheckpointRevision *int64 `json:"workspace_checkpoint_revision"`
	}
	if len(row.operationResult) == 0 || json.Unmarshal([]byte(row.operationResult), &identity) != nil ||
		identity.WorkspaceCheckpointRevision == nil {
		return false
	}
	return identity.TaskID == taskID && identity.WorkspaceID == baseline.WorkspaceID &&
		identity.BindingVersion == baseline.WorkspaceBindingVersion && identity.WorkspaceViewID == baseline.BaselineViewID &&
		*identity.WorkspaceCheckpointRevision == baseline.CheckpointRevision
}

func validReplayGitSHA1(value string) bool {
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded) == 20 && value == strings.ToLower(value)
}

func taskValidationCandidateRunnerMatchesFinalProof(fact app.TaskValidationReplayCheckEvidence,
	current taskValidationReplayTask, proof *app.TaskValidationFinalWorkspaceSnapshotProof) bool {
	runner := fact.RegressionRunnerEvidence
	return proof != nil && runner != nil && runner.FinalCandidateSnapshotVerified &&
		fact.WorkspaceID == proof.WorkspaceID && fact.WorkspaceBindingVersion == proof.BindingVersion &&
		fact.WorkspaceCheckpointRevision == proof.WorkspaceCheckpointRevision && fact.WorkspaceViewID == proof.ViewID &&
		fact.WorkspaceSnapshotSHA256Before == proof.SnapshotSHA256 && fact.WorkspaceSnapshotSHA256After == proof.SnapshotSHA256 &&
		fact.InputRevision == proof.InputRevision && fact.InputManifestSHA256 == proof.InputManifestSHA256 &&
		proof.WorkspaceID == current.workspaceID && proof.WorkspaceCheckpointRevision == current.checkpointRevision.Int64
}

func (s *Store) readTaskValidationPairBaselineEvidence(ctx context.Context, tx pgx.Tx, claim app.TaskValidationReviewClaim,
	projection *app.TaskValidationIssueBaselineReplayEvidence) (app.TaskGitHubIssueBaselineEvidence, bool, error) {
	var evidence app.TaskGitHubIssueBaselineEvidence
	if projection == nil || projection.ReceiptCount != 1 || !validReplayDigest(projection.ReceiptSHA256) {
		return evidence, false, nil
	}
	rows, err := tx.Query(ctx, `SELECT id FROM task_github_issue_baselines
WHERE owner_id=$1 AND task_id=$2 AND task_revision=$3 ORDER BY id FOR SHARE`, claim.OwnerID, claim.TaskID, claim.TaskRevision)
	if err != nil {
		return evidence, false, fmt.Errorf("read unique B01 source inventory for regression pair: %w", err)
	}
	ids := make([]int64, 0, 2)
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return evidence, false, fmt.Errorf("scan B01 source inventory identity: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return evidence, false, fmt.Errorf("iterate B01 source inventory identities: %w", err)
	}
	rows.Close()
	if len(ids) != 1 {
		return evidence, false, nil
	}
	record, err := s.loadTaskGitHubIssueBaseline(ctx, tx, ids[0])
	if err != nil {
		if !taskReplayOperationResultExpired(err) && (domain.CodeOf(err) == domain.CodeInvalidState || domain.CodeOf(err) == domain.CodeNotFound) {
			return evidence, false, nil
		}
		return evidence, false, err
	}
	if !record.Evidence.MatchesSourceContent || record.Evidence.BaselineView == nil || !record.Evidence.BaselineView.ReadOnly ||
		hex.EncodeToString(record.Evidence.ReceiptSHA256) != projection.ReceiptSHA256 ||
		record.Evidence.BaselineView.ViewID != projection.BaselineViewID ||
		record.Evidence.BaselineView.SnapshotSHA256 != projection.BaselineViewSHA256 ||
		record.Evidence.BaselineView.PairingReceiptSHA256 != projection.PairingReceiptSHA256 ||
		record.Evidence.WorkspaceID != projection.WorkspaceID ||
		record.Evidence.BindingVersion != projection.WorkspaceBindingVersion ||
		record.Evidence.InputRevision != projection.InputRevision ||
		record.Evidence.CheckpointRevision != projection.CheckpointRevision ||
		record.Evidence.CommitSHA != projection.CommitSHA || record.Evidence.RootTreeSHA != projection.RootTreeSHA {
		return evidence, false, nil
	}
	return record.Evidence, true, nil
}

func taskValidationIssueBaselineSourceInventory(evidence app.TaskGitHubIssueBaselineEvidence) (map[string]string, bool) {
	type treeNode struct {
		Path string `json:"path"`
		Mode string `json:"mode"`
		Type string `json:"type"`
		SHA  string `json:"sha"`
		Size *int64 `json:"size"`
	}
	type treeResult struct {
		SHA       string     `json:"sha"`
		TreeSHA   string     `json:"tree_sha"`
		Truncated *bool      `json:"truncated"`
		Tree      []treeNode `json:"tree"`
	}
	type sourceResult struct {
		Path     string `json:"path"`
		SHA      string `json:"sha"`
		Size     *int64 `json:"size"`
		Content  string `json:"content"`
		Encoding string `json:"encoding"`
	}
	var tree *treeResult
	sourceOperations := make(map[string]app.TaskGitHubIssueBaselineOperation)
	for _, operation := range evidence.Operations {
		structured, ok := taskValidationMCPStructuredContent(operation.Result)
		if !ok {
			return nil, false
		}
		switch operation.Kind {
		case app.TaskGitHubIssueBaselineReadTree:
			var parsed treeResult
			if tree != nil || json.Unmarshal(structured, &parsed) != nil || parsed.Truncated == nil || *parsed.Truncated ||
				(len(parsed.SHA) == 0 && len(parsed.TreeSHA) == 0) ||
				parsed.SHA != "" && parsed.SHA != evidence.RootTreeSHA ||
				parsed.TreeSHA != "" && parsed.TreeSHA != evidence.RootTreeSHA ||
				parsed.SHA != "" && parsed.TreeSHA != "" && parsed.SHA != parsed.TreeSHA {
				return nil, false
			}
			tree = &parsed
		case app.TaskGitHubIssueBaselineReadSource:
			if operation.Path == "" || operation.Path != path.Clean(operation.Path) {
				return nil, false
			}
			if _, exists := sourceOperations[operation.Path]; exists {
				return nil, false
			}
			sourceOperations[operation.Path] = operation
		}
	}
	if tree == nil || len(tree.Tree) == 0 || len(sourceOperations) == 0 {
		return nil, false
	}
	expected := make(map[string]treeNode)
	folded := make(map[string]struct{})
	for _, node := range tree.Tree {
		if workspace.ValidateRelativePath(node.Path) != nil || !validReplayGitSHA1(node.SHA) {
			return nil, false
		}
		key := strings.ToLower(node.Path)
		if _, exists := folded[key]; exists {
			return nil, false
		}
		folded[key] = struct{}{}
		switch node.Type {
		case "blob":
			if node.Size == nil || *node.Size < 0 || node.Mode != "100644" && node.Mode != "100755" && node.Mode != "120000" {
				return nil, false
			}
			expected[node.Path] = node
		case "tree":
			if node.Mode != "040000" {
				return nil, false
			}
		default:
			return nil, false
		}
	}
	if len(expected) == 0 || len(expected) != len(sourceOperations) {
		return nil, false
	}
	contentDigests := make(map[string]string, len(expected))
	for pathValue, node := range expected {
		operation, exists := sourceOperations[pathValue]
		if !exists {
			return nil, false
		}
		structured, ok := taskValidationMCPStructuredContent(operation.Result)
		if !ok {
			return nil, false
		}
		var source sourceResult
		if json.Unmarshal(structured, &source) != nil || source.Path != pathValue || source.SHA != node.SHA ||
			source.Size == nil || *source.Size != *node.Size {
			return nil, false
		}
		var content []byte
		switch strings.ToLower(source.Encoding) {
		case "base64":
			decoded, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(source.Content), ""))
			if err != nil {
				return nil, false
			}
			content = decoded
		case "", "utf-8", "utf8":
			content = []byte(source.Content)
		default:
			return nil, false
		}
		if int64(len(content)) != *node.Size || taskValidationGitBlobSHA1(content) != node.SHA {
			return nil, false
		}
		digest := sha256.Sum256(content)
		contentDigests[pathValue] = hex.EncodeToString(digest[:])
	}
	return contentDigests, true
}

func taskValidationMCPStructuredContent(raw []byte) ([]byte, bool) {
	var result struct {
		IsError           bool            `json:"is_error"`
		Unsupported       bool            `json:"unsupported_content"`
		StructuredContent json.RawMessage `json:"structured_content"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &result) != nil || result.IsError || result.Unsupported ||
		len(result.StructuredContent) == 0 || bytes.Equal(bytes.TrimSpace(result.StructuredContent), []byte("null")) {
		return nil, false
	}
	var content []byte
	if json.Unmarshal(result.StructuredContent, &content) == nil {
		return content, len(content) > 0
	}
	if json.Valid(result.StructuredContent) {
		return append([]byte(nil), result.StructuredContent...), true
	}
	return nil, false
}

func taskValidationGitBlobSHA1(content []byte) string {
	hasher := sha1.New()
	_, _ = fmt.Fprintf(hasher, "blob %d\x00", len(content))
	_, _ = hasher.Write(content)
	return hex.EncodeToString(hasher.Sum(nil))
}

const maxTaskValidationPairOverlayFiles = 4096

func taskValidationPairOverlayMatchesCandidate(pair *taskValidationRegressionTestPairReceipt, packageSelector string,
	candidateFiles []workspace.File, baselineSources map[string]string) bool {
	if pair == nil || len(pair.OverlayFiles) == 0 || len(pair.OverlayFiles) > maxTaskValidationPairOverlayFiles ||
		len(baselineSources) == 0 {
		return false
	}
	candidateByPath := make(map[string]workspace.File, len(candidateFiles))
	for _, file := range candidateFiles {
		key := strings.ToLower(file.Path)
		if _, exists := candidateByPath[key]; exists {
			return false
		}
		candidateByPath[key] = file
	}
	expectedDirectory := packageSelector
	if expectedDirectory != "." {
		expectedDirectory = strings.TrimPrefix(expectedDirectory, "./")
	}
	seenPaths := make(map[string]struct{}, len(pair.OverlayFiles))
	packageName := ""
	targetChanged := false
	digestFiles := make([]taskValidationRegressionOverlayDigestFile, 0, len(pair.OverlayFiles))
	for _, overlay := range pair.OverlayFiles {
		if workspace.ValidateRelativePath(overlay.Path) != nil || !strings.HasSuffix(overlay.Path, "_test.go") ||
			path.Dir(overlay.Path) != expectedDirectory || overlay.Kind != "test" && overlay.Kind != "xtest" ||
			overlay.Package == "" || strings.TrimSpace(overlay.Package) != overlay.Package ||
			strings.ContainsAny(overlay.Package, "\\ \t\r\n\x00") || path.Clean(overlay.Package) != overlay.Package ||
			overlay.SizeBytes < 1 || overlay.SizeBytes > workspace.MaxSyncBlockBytes || overlay.Mode > 0777 ||
			!validReplayDigest(overlay.SHA256) || len(overlay.Chunks) != 1 ||
			overlay.Chunks[0].SHA256 != overlay.SHA256 || overlay.Chunks[0].SizeBytes != overlay.SizeBytes {
			return false
		}
		if packageName == "" {
			packageName = overlay.Package
		} else if overlay.Package != packageName {
			return false
		}
		foldedPath := strings.ToLower(overlay.Path)
		if _, exists := seenPaths[foldedPath]; exists {
			return false
		}
		seenPaths[foldedPath] = struct{}{}
		file, exists := candidateByPath[foldedPath]
		if !exists || !file.MetadataKnown || workspace.CanonicalFileKind(file.Kind) != workspace.FileKindRegular ||
			file.HardlinkTo != "" || file.SymlinkTarget != "" || len(file.Xattrs) != 0 || file.ACL != nil ||
			file.Path != overlay.Path || file.SizeBytes != overlay.SizeBytes || file.Mode != overlay.Mode ||
			file.SHA256 != overlay.SHA256 || len(file.Chunks) != 1 || file.Chunks[0] != overlay.Chunks[0] ||
			file.Chunks[0].SizeBytes > workspace.MaxSyncBlockBytes || file.Chunks[0].SizeBytes != file.SizeBytes ||
			file.Chunks[0].SHA256 != file.SHA256 {
			return false
		}
		if overlay.Path == pair.TargetTestPath {
			if sourceSHA, exists := baselineSources[overlay.Path]; !exists || sourceSHA != overlay.SHA256 {
				targetChanged = true
			}
		}
		digestFiles = append(digestFiles, taskValidationRegressionOverlayDigestFile{
			Path: overlay.Path, Package: overlay.Package, Kind: overlay.Kind, SizeBytes: overlay.SizeBytes,
			Mode: overlay.Mode, SHA256: overlay.SHA256,
		})
	}
	sort.Slice(digestFiles, func(i, j int) bool { return digestFiles[i].Path < digestFiles[j].Path })
	encoded, err := json.Marshal(digestFiles)
	if err != nil {
		return false
	}
	digest := sha256.Sum256(encoded)
	recomputed := hex.EncodeToString(digest[:])
	return targetChanged && recomputed == pair.OverlaySHA256 && pair.TestDefinitionSHA256 == recomputed
}

type taskValidationRegressionOverlayDigestFile struct {
	Path      string `json:"path"`
	Package   string `json:"package"`
	Kind      string `json:"kind"`
	SizeBytes int64  `json:"size_bytes"`
	Mode      uint32 `json:"mode"`
	SHA256    string `json:"sha256"`
}

func taskValidationPairRunnerReceiptsMatch(pair *taskValidationRegressionTestPairReceipt,
	check task.PlanVerificationCheck, claim app.TaskValidationReviewClaim, current taskValidationReplayTask,
	row taskValidationReplayBinding, shell taskValidationReplayShellResult,
	baseline *app.TaskValidationIssueBaselineReplayEvidence, candidateFact app.TaskValidationReplayCheckEvidence,
	testName string) bool {
	if pair == nil || pair.BaselineRunner == nil || pair.CandidateRunner == nil || shell.CoverageReceipt == nil ||
		!taskValidationRunnerCoverageReceiptsEqual(shell.CoverageReceipt, pair.CandidateRunner) ||
		pair.CandidateRunner.ExitCode != shell.ExitCode || pair.BaselineRunner.ExitCode == 0 ||
		pair.BaselineRunner.OperationID != row.executionID || pair.CandidateRunner.OperationID != row.executionID ||
		pair.BaselineRunner.TestDefinitionSHA256 != pair.BaselineRunner.DiscoveredSourceInventorySHA256 ||
		pair.CandidateRunner.TestDefinitionSHA256 != pair.CandidateRunner.DiscoveredSourceInventorySHA256 ||
		pair.BaselineRunner.TestDefinitionSHA256 != pair.CandidateRunner.TestDefinitionSHA256 ||
		pair.BaselineRunner.PackageSelector != pair.PackageSelector || pair.CandidateRunner.PackageSelector != pair.PackageSelector ||
		pair.BaselineRunner.TestSelector != "^"+testName+"$" || pair.CandidateRunner.TestSelector != "^"+testName+"$" ||
		pair.BaselineRunner.DiscoveredTestInventoryCount != 1 || pair.BaselineRunner.ExecutedTestInventoryCount != 1 ||
		pair.CandidateRunner.DiscoveredTestInventoryCount != 1 || pair.CandidateRunner.ExecutedTestInventoryCount != 1 ||
		pair.BaselineRunner.SkippedTestCount != 0 || pair.BaselineRunner.SkippedTestRootCount != 0 ||
		pair.CandidateRunner.SkippedTestCount != 0 || pair.CandidateRunner.SkippedTestRootCount != 0 {
		return false
	}
	if !validTaskValidationRegressionRunnerReceipt(pair.CandidateRunner, check, claim, current, row, shell) {
		return false
	}
	baselineCheckpoint := baseline.CheckpointRevision
	baselineRow := row
	baselineRow.operationCheckpoint = baselineCheckpoint
	baselineShell := shell
	baselineShell.ExitCode = pair.BaselineRunner.ExitCode
	baselineShell.TimedOut = false
	baselineShell.WorkspaceViewID = baseline.BaselineViewID
	baselineShell.WorkspaceCheckpointRevision = &baselineCheckpoint
	baselineShell.WorkspaceSnapshotSHA256Before = baseline.BaselineViewSHA256
	baselineShell.WorkspaceSnapshotSHA256After = baseline.BaselineViewSHA256
	baselineShell.CoverageReceipt = pair.BaselineRunner
	if !validTaskValidationRegressionRunnerReceipt(pair.BaselineRunner, check, claim, current, baselineRow, baselineShell) {
		return false
	}
	candidateEvidence := taskValidationRegressionRunnerEvidence(pair.CandidateRunner, shell.ExitCode, true)
	if candidateEvidence == nil || candidateFact.RegressionRunnerEvidence == nil || *candidateEvidence != *candidateFact.RegressionRunnerEvidence ||
		pair.CandidateRunner.WorkspaceViewID != candidateFact.WorkspaceViewID ||
		pair.CandidateRunner.WorkspaceCheckpointRevision == nil ||
		*pair.CandidateRunner.WorkspaceCheckpointRevision != candidateFact.WorkspaceCheckpointRevision ||
		pair.CandidateRunner.WorkspaceSnapshotSHA256After != candidateFact.WorkspaceSnapshotSHA256After ||
		pair.CandidateRunner.BindingVersion != candidateFact.WorkspaceBindingVersion ||
		candidateFact.WorkspaceID != baseline.WorkspaceID || candidateFact.InputRevision != baseline.InputRevision ||
		candidateFact.InputManifestSHA256 != baseline.InputManifestSHA256 {
		return false
	}
	return true
}

func taskValidationRunnerCoverageReceiptsEqual(left, right *app.TaskValidationRunnerCoverageReceipt) bool {
	if left == nil || right == nil {
		return left == right
	}
	leftJSON, leftErr := json.Marshal(left)
	rightJSON, rightErr := json.Marshal(right)
	return leftErr == nil && rightErr == nil && bytes.Equal(leftJSON, rightJSON)
}

func taskValidationRegressionRunnerEvidence(receipt *app.TaskValidationRunnerCoverageReceipt, exitCode int,
	finalCandidateVerified bool) *app.TaskValidationRegressionRunnerEvidence {
	if receipt == nil || receipt.WorkspaceCheckpointRevision == nil {
		return nil
	}
	return &app.TaskValidationRegressionRunnerEvidence{
		OperationID: receipt.OperationID, TestDefinitionSHA256: receipt.TestDefinitionSHA256,
		EnvironmentSHA256: receipt.EnvironmentSHA256, ToolchainSHA256: receipt.ToolchainSHA256,
		WorkspaceID: receipt.WorkspaceID, WorkspaceBindingVersion: receipt.BindingVersion,
		WorkspaceCheckpointRevision: *receipt.WorkspaceCheckpointRevision,
		WorkspaceViewID:             receipt.WorkspaceViewID,
		WorkspaceSnapshotSHA256:     receipt.WorkspaceSnapshotSHA256After,
		DiscoveredTestCount:         receipt.DiscoveredTestInventoryCount,
		ExecutedTestCount:           receipt.ExecutedTestInventoryCount,
		PassedTestEventCount:        receipt.PassedTestCount,
		FailedTestEventCount:        receipt.FailedTestCount,
		SkippedTestEventCount:       receipt.SkippedTestCount,
		PassedTestRootCount:         receipt.PassedTestRootCount,
		FailedTestRootCount:         receipt.FailedTestRootCount,
		SkippedTestRootCount:        receipt.SkippedTestRootCount,
		FailureSignatureSHA256:      receipt.FailureSignatureSHA256,
		ExitCode:                    exitCode, ParserComplete: receipt.ParserComplete,
		FinalCandidateSnapshotVerified: finalCandidateVerified,
	}
}

func (s *Store) taskValidationRegressionPairReplay(ctx context.Context, tx pgx.Tx, claim app.TaskValidationReviewClaim,
	plan task.Plan, candidateFact app.TaskValidationReplayCheckEvidence, operation taskValidationPairReplayOperation,
	baseline *app.TaskValidationIssueBaselineReplayEvidence, current taskValidationReplayTask,
	finalProof *app.TaskValidationFinalWorkspaceSnapshotProof, requirementID task.PlanVerificationRequirementID) (
	*app.TaskValidationRegressionRunnerEvidence, app.TaskValidationRedGreenPairState, bool, error) {
	pending := app.TaskValidationRedGreenPairPending
	if !taskValidationIssueBaselinePairIdentity(baseline, current) || finalProof == nil || operation.receipt == nil ||
		candidateFact.OperationID != operation.row.executionID || candidateFact.CheckID != operation.row.planStepID ||
		candidateFact.Status != app.TaskValidationReplayPass || !candidateFact.ActualCoverageVerified ||
		candidateFact.RegressionRunnerEvidence == nil || !candidateFact.RegressionRunnerEvidence.FinalCandidateSnapshotVerified ||
		!taskValidationCandidateRunnerMatchesFinalProof(candidateFact, current, finalProof) {
		return nil, pending, false, nil
	}
	checkStep, check := replayPlanStep(plan, candidateFact.CheckID)
	testName, packageSelector, targetOK := taskValidationPlanTargetedGoTestIdentity(check)
	if checkStep.ID != candidateFact.CheckID || !targetOK ||
		len(check.RequirementIDs) != 1 ||
		check.RequirementIDs[0] != requirementID || requirementID == "" || operation.row.executionKind != "operation" ||
		operation.row.operationTaskRevision != claim.TaskRevision || operation.row.operationWorkspaceID != baseline.WorkspaceID ||
		operation.row.operationBindingVersion != baseline.WorkspaceBindingVersion ||
		operation.row.operationInputRevision != baseline.InputRevision ||
		operation.row.operationCheckpoint != current.checkpointRevision.Int64 ||
		operation.row.operationHostID != current.hostID || operation.row.operationRuntimeGeneration < 1 ||
		operation.row.operationRuntimeInstanceID == "" || operation.row.operationControlVersion < 0 ||
		operation.shell.TaskID != claim.TaskID || operation.shell.WorkspaceID != current.workspaceID ||
		operation.shell.BindingVersion != baseline.WorkspaceBindingVersion ||
		operation.shell.WorkspaceViewID != finalProof.ViewID || operation.shell.WorkspaceCheckpointRevision == nil ||
		*operation.shell.WorkspaceCheckpointRevision != current.checkpointRevision.Int64 ||
		operation.shell.WorkspaceSnapshotSHA256Before != finalProof.SnapshotSHA256 ||
		operation.shell.WorkspaceSnapshotSHA256After != finalProof.SnapshotSHA256 ||
		baseline.BaselineSourceViewID != finalProof.ViewID || baseline.BaselineSourceSHA256 != baseline.BaselineViewSHA256 {
		return nil, pending, false, nil
	}
	pair := operation.receipt
	if pair.Version != 1 || pair.PairingReceiptSHA256 != baseline.PairingReceiptSHA256 ||
		pair.BaselineViewID != baseline.BaselineViewID || pair.BaselineCheckpointRevision != baseline.CheckpointRevision ||
		pair.BaselineSnapshotSHA256 != baseline.BaselineViewSHA256 ||
		pair.CandidateViewID != finalProof.ViewID || pair.CandidateCheckpointRevision != finalProof.WorkspaceCheckpointRevision ||
		pair.CandidateCheckpointRevision <= pair.BaselineCheckpointRevision ||
		pair.CandidateSnapshotSHA256 != finalProof.SnapshotSHA256 ||
		pair.PackageSelector != packageSelector || pair.TargetTestName != testName || pair.TestSelector != "^"+testName+"$" ||
		!validReplayDigest(pair.OverlaySHA256) || pair.TestDefinitionSHA256 != pair.OverlaySHA256 ||
		pair.BaselineRunner == nil || pair.CandidateRunner == nil ||
		pair.BaselineRunner.EnvironmentSHA256 != pair.CandidateRunner.EnvironmentSHA256 ||
		pair.BaselineRunner.ToolchainSHA256 != pair.CandidateRunner.ToolchainSHA256 {
		return nil, pending, false, nil
	}
	baselineEvidence, ok, err := s.readTaskValidationPairBaselineEvidence(ctx, tx, claim, baseline)
	if err != nil || !ok {
		return nil, pending, false, err
	}
	baselineSources, sourcesOK := taskValidationIssueBaselineSourceInventory(baselineEvidence)
	if !sourcesOK {
		return nil, pending, false, nil
	}
	candidateFiles, emptyDirectories, directories, err := loadWorkspaceRestoreSnapshot(ctx, tx,
		current.workspaceID, current.checkpointRevision.Int64)
	if err != nil {
		return nil, pending, false, nil
	}
	candidateSnapshotSHA, err := taskValidationWorkspaceSnapshotSHA256(candidateFiles, emptyDirectories, directories)
	if err != nil || candidateSnapshotSHA != finalProof.SnapshotSHA256 ||
		!taskValidationPairOverlayMatchesCandidate(pair, packageSelector, candidateFiles, baselineSources) {
		return nil, pending, false, nil
	}
	if !taskValidationPairRunnerReceiptsMatch(pair, *check, claim, current, operation.row, operation.shell,
		baseline, candidateFact, testName) {
		return nil, pending, false, nil
	}
	baseRunnerEvidence := taskValidationRegressionRunnerEvidence(pair.BaselineRunner, 1, false)
	candidateRunnerEvidence := *candidateFact.RegressionRunnerEvidence
	if baseRunnerEvidence == nil || pair.BaselineRunner.FailedTestRootCount != 1 ||
		pair.BaselineRunner.PassedTestRootCount != 0 || pair.BaselineRunner.SkippedTestRootCount != 0 ||
		pair.CandidateRunner.PassedTestRootCount != 1 || pair.CandidateRunner.FailedTestRootCount != 0 ||
		pair.CandidateRunner.SkippedTestRootCount != 0 || pair.CandidateRunner.FailedTestCount != 0 ||
		pair.CandidateRunner.SkippedTestCount != 0 || pair.CandidateRunner.FailureSignatureSHA256 != "" {
		return nil, pending, false, nil
	}
	baselineRun, baselineOK := taskValidationRegressionRunReceipt(claim, plan, candidateFact.CheckID, requirementID,
		operation.row.executionID+":baseline", pair.TestDefinitionSHA256, baseline.ReceiptSHA256, *baseRunnerEvidence,
		app.TaskValidationRegressionSourceIdentity{Kind: app.TaskValidationRegressionGitCommit,
			CommitSHA: baseline.CommitSHA, RootTreeSHA: baseline.RootTreeSHA, WorkspaceID: baseline.WorkspaceID,
			WorkspaceBindingVersion: baseline.WorkspaceBindingVersion, WorkspaceCheckpointRevision: baseline.CheckpointRevision,
			WorkspaceViewID: baseline.BaselineViewID, WorkspaceSnapshotSHA256: baseline.BaselineViewSHA256,
			ContentMatchesSource: true})
	candidateRun, candidateOK := taskValidationRegressionRunReceipt(claim, plan, candidateFact.CheckID, requirementID,
		operation.row.executionID+":candidate", pair.TestDefinitionSHA256, baseline.ReceiptSHA256, candidateRunnerEvidence,
		app.TaskValidationRegressionSourceIdentity{Kind: app.TaskValidationRegressionWorkspaceSnapshot,
			WorkspaceID: current.workspaceID, WorkspaceBindingVersion: baseline.WorkspaceBindingVersion,
			WorkspaceCheckpointRevision: current.checkpointRevision.Int64, WorkspaceViewID: finalProof.ViewID,
			WorkspaceSnapshotSHA256: finalProof.SnapshotSHA256, ContentMatchesSource: true})
	if !baselineOK || !candidateOK {
		return nil, pending, false, nil
	}
	pairEvidence := app.TaskValidationRedGreenPairEvidence{
		StoreVerified: true, ExpectedTestCount: 1,
		ExpectedFailureSignatureSHA256: baseRunnerEvidence.FailureSignatureSHA256,
		FinalCandidateSnapshotSHA256:   finalProof.SnapshotSHA256,
		Baseline:                       baselineRun, Candidate: candidateRun,
	}
	return baseRunnerEvidence, app.EvaluateTaskValidationRedGreenPair(pairEvidence), true, nil
}

func taskValidationRegressionRunReceipt(claim app.TaskValidationReviewClaim, plan task.Plan, checkID string,
	requirementID task.PlanVerificationRequirementID, receiptID, testDefinitionSHA256, issueBaselineReceiptSHA256 string,
	runner app.TaskValidationRegressionRunnerEvidence,
	source app.TaskValidationRegressionSourceIdentity) (app.TaskValidationRegressionRunReceipt, bool) {
	if runner.OperationID == "" || !validTaskValidationReplayIdentifier(receiptID, 256) || !validReplayDigest(testDefinitionSHA256) ||
		!runner.ParserComplete || runner.DiscoveredTestCount < 1 ||
		runner.ExecutedTestCount != runner.DiscoveredTestCount || runner.PassedTestRootCount < 0 ||
		runner.FailedTestRootCount < 0 || runner.SkippedTestRootCount != 0 ||
		runner.PassedTestRootCount+runner.FailedTestRootCount != runner.ExecutedTestCount ||
		runner.PassedTestEventCount < runner.PassedTestRootCount || runner.FailedTestEventCount < runner.FailedTestRootCount ||
		runner.SkippedTestEventCount != 0 || !validReplayDigest(runner.TestDefinitionSHA256) ||
		!validReplayDigest(runner.EnvironmentSHA256) || !validReplayDigest(runner.ToolchainSHA256) {
		return app.TaskValidationRegressionRunReceipt{}, false
	}
	receipt := app.TaskValidationRegressionRunReceipt{
		StoreVerified: true, ReceiptID: receiptID, TaskID: claim.TaskID, TaskRevision: claim.TaskRevision,
		PlanRevision: plan.Revision, CheckID: checkID, RequirementID: string(requirementID),
		IssueBaselineReceiptSHA256: issueBaselineReceiptSHA256,
		TestDefinitionSHA256:       testDefinitionSHA256, EnvironmentSHA256: runner.EnvironmentSHA256,
		ToolchainSHA256: runner.ToolchainSHA256, Source: source, ExitCode: runner.ExitCode,
		DiscoveredTests: runner.DiscoveredTestCount, ExecutedTests: runner.ExecutedTestCount,
		PassedTests: runner.PassedTestRootCount, FailedTests: runner.FailedTestRootCount,
		SkippedTests: runner.SkippedTestRootCount, PassedTestEvents: runner.PassedTestEventCount,
		FailedTestEvents: runner.FailedTestEventCount, SkippedTestEvents: runner.SkippedTestEventCount,
		FailureSignatureSHA256: runner.FailureSignatureSHA256,
	}
	digest, err := app.TaskValidationRegressionRunReceiptSHA256(receipt)
	if err != nil || !validReplayDigest(digest) {
		return app.TaskValidationRegressionRunReceipt{}, false
	}
	receipt.ReceiptSHA256 = digest
	return receipt, true
}

func taskValidationReplayCoverageReceipt(shell taskValidationReplayShellResult) *app.TaskValidationRunnerCoverageReceipt {
	topLevel, nested := shell.CoverageReceipt, (*app.TaskValidationRunnerCoverageReceipt)(nil)
	if shell.VerificationCheck != nil {
		nested = shell.VerificationCheck.RunnerCoverage
	}
	if topLevel != nil && nested != nil {
		topBytes, topErr := json.Marshal(topLevel)
		nestedBytes, nestedErr := json.Marshal(nested)
		if topErr != nil || nestedErr != nil || !bytes.Equal(topBytes, nestedBytes) {
			return nil
		}
	}
	if topLevel != nil {
		return topLevel
	}
	return nested
}

const taskValidationRunnerCoverageScopeContract = "go_test_test_functions_only; examples/benchmarks/fuzz-target unsupported"

func validTaskValidationRunnerCoverageReceipt(receipt *app.TaskValidationRunnerCoverageReceipt,
	check task.PlanVerificationCheck, claim app.TaskValidationReviewClaim, current taskValidationReplayTask,
	row taskValidationReplayBinding, shell taskValidationReplayShellResult) bool {
	if !validTaskValidationRunnerReceiptIdentity(receipt, check, claim, current, row, shell) ||
		receipt.PassedTestCount < receipt.ExecutedTestInventoryCount || receipt.FailedTestCount != 0 ||
		receipt.SkippedTestCount != 0 || shell.ExitCode != 0 || shell.TimedOut || shell.StdoutTruncated || shell.StderrTruncated {
		return false
	}
	return true
}

const maxTaskValidationRegressionTestEvents = 1 << 20

func validTaskValidationRegressionRunnerReceipt(receipt *app.TaskValidationRunnerCoverageReceipt,
	check task.PlanVerificationCheck, claim app.TaskValidationReviewClaim, current taskValidationReplayTask,
	row taskValidationReplayBinding, shell taskValidationReplayShellResult) bool {
	if !validTaskValidationRunnerReceiptIdentity(receipt, check, claim, current, row, shell) ||
		!validReplayDigest(receipt.TestDefinitionSHA256) ||
		receipt.TestDefinitionSHA256 != receipt.DiscoveredSourceInventorySHA256 ||
		!validReplayDigest(receipt.EnvironmentSHA256) || !validReplayDigest(receipt.ToolchainSHA256) ||
		receipt.ToolchainSHA256 != contract.TrustedGoToolchainSHA256(receipt.RunnerVersion) ||
		receipt.ExecutedTestInventoryCount > maxTaskValidationRegressionTestEvents ||
		receipt.DiscoveredTestInventoryCount > maxTaskValidationRegressionTestEvents ||
		receipt.PassedTestRootCount > maxTaskValidationRegressionTestEvents ||
		receipt.FailedTestRootCount > maxTaskValidationRegressionTestEvents ||
		receipt.SkippedTestRootCount > maxTaskValidationRegressionTestEvents ||
		receipt.PassedTestRootCount < 0 || receipt.FailedTestRootCount < 0 || receipt.SkippedTestRootCount < 0 ||
		receipt.PassedTestRootCount+receipt.FailedTestRootCount+receipt.SkippedTestRootCount != receipt.ExecutedTestInventoryCount ||
		receipt.PassedTestCount < receipt.PassedTestRootCount || receipt.FailedTestCount < receipt.FailedTestRootCount ||
		receipt.SkippedTestCount < receipt.SkippedTestRootCount ||
		receipt.PassedTestCount < 0 || receipt.FailedTestCount < 0 || receipt.SkippedTestCount < 0 ||
		receipt.PassedTestCount > maxTaskValidationRegressionTestEvents*4 ||
		receipt.FailedTestCount > maxTaskValidationRegressionTestEvents*4 ||
		receipt.SkippedTestCount > maxTaskValidationRegressionTestEvents*4 ||
		receipt.PassedTestCount+receipt.FailedTestCount+receipt.SkippedTestCount > maxTaskValidationRegressionTestEvents*4 ||
		(receipt.FailedTestRootCount > 0) != (receipt.FailedTestCount > 0) ||
		(receipt.FailedTestRootCount > 0) != (shell.ExitCode != 0) || shell.TimedOut {
		return false
	}
	if receipt.FailedTestRootCount == 0 {
		return receipt.FailureSignatureSHA256 == ""
	}
	return validReplayDigest(receipt.FailureSignatureSHA256)
}

func validTaskValidationRunnerReceiptIdentity(receipt *app.TaskValidationRunnerCoverageReceipt,
	check task.PlanVerificationCheck, claim app.TaskValidationReviewClaim, current taskValidationReplayTask,
	row taskValidationReplayBinding, shell taskValidationReplayShellResult) bool {
	if receipt == nil || check.Kind != task.PlanVerificationCheckTest || receipt.Version != 1 ||
		receipt.OperationID == "" || receipt.OperationID != row.executionID || receipt.Runner != "go" ||
		!validGoRunnerVersion(receipt.RunnerVersion) || receipt.ScopeContract != taskValidationRunnerCoverageScopeContract ||
		receipt.EnvironmentSHA256 != contract.TrustedGoEnvironmentSHA256() ||
		receipt.ToolchainSHA256 != contract.TrustedGoToolchainSHA256(receipt.RunnerVersion) ||
		receipt.ScopeMode != string(check.ScopeMode) || !receipt.ParserComplete ||
		receipt.TaskID != claim.TaskID || receipt.WorkspaceID != current.workspaceID ||
		receipt.WorkspaceDirectory != claim.TaskID+"/"+receipt.WorkspaceViewID ||
		receipt.BindingVersion != row.operationBindingVersion || receipt.WorkspaceViewID != shell.WorkspaceViewID ||
		receipt.WorkspaceCheckpointRevision == nil || *receipt.WorkspaceCheckpointRevision != row.operationCheckpoint ||
		receipt.WorkspaceCWD != "." || receipt.WorkspaceSnapshotSHA256Before != shell.WorkspaceSnapshotSHA256Before ||
		receipt.WorkspaceSnapshotSHA256After != shell.WorkspaceSnapshotSHA256After ||
		!validReplayDigest(receipt.WorkspaceSnapshotSHA256Before) ||
		receipt.WorkspaceSnapshotSHA256Before != receipt.WorkspaceSnapshotSHA256After ||
		!validReplayDigest(receipt.ExactCommandSHA256) ||
		!validReplayDigest(receipt.DiscoveredSourceInventorySHA256) || receipt.DiscoveredSourceInventoryCount < 1 ||
		!validReplayDigest(receipt.DiscoveredPackageInventorySHA256) || receipt.DiscoveredPackageInventoryCount < 1 ||
		!validReplayDigest(receipt.ExecutedPackageInventorySHA256) || receipt.ExecutedPackageInventoryCount < 1 ||
		receipt.DiscoveredPackageInventorySHA256 != receipt.ExecutedPackageInventorySHA256 ||
		receipt.DiscoveredPackageInventoryCount != receipt.ExecutedPackageInventoryCount ||
		!validReplayDigest(receipt.DiscoveredTestInventorySHA256) || receipt.DiscoveredTestInventoryCount < 1 ||
		!validReplayDigest(receipt.ExecutedTestInventorySHA256) || receipt.ExecutedTestInventoryCount < 1 ||
		receipt.DiscoveredTestInventorySHA256 != receipt.ExecutedTestInventorySHA256 ||
		receipt.DiscoveredTestInventoryCount != receipt.ExecutedTestInventoryCount {
		return false
	}
	commandDigest := sha256.Sum256([]byte(check.Command))
	if receipt.ExactCommandSHA256 != hex.EncodeToString(commandDigest[:]) {
		return false
	}
	switch check.ScopeMode {
	case task.PlanVerificationScopeFullSuite:
		return check.Command == "go test ./..." && len(check.Selectors) == 0 &&
			receipt.PackageSelector == "./..." && receipt.TestSelector == ""
	case task.PlanVerificationScopeTargeted:
		selector, packageSelector, ok := taskValidationPlanTargetedGoTestIdentity(&check)
		return ok && receipt.PackageSelector == packageSelector && receipt.TestSelector == "^"+selector+"$"
	default:
		return false
	}
}

func taskValidationPlanTargetedGoTestIdentity(check *task.PlanVerificationCheck) (string, string, bool) {
	if check == nil || check.ScopeMode != task.PlanVerificationScopeTargeted || len(check.Selectors) != 1 ||
		len(check.CoveragePaths) != 1 {
		return "", "", false
	}
	testName, packageSelector, parsed := app.ParseTaskValidationRegressionGoTestCommand(check.Command)
	if !parsed || !validExactGoTestName(testName) || check.Selectors[0] != testName {
		return "", "", false
	}
	coveragePath := strings.TrimPrefix(packageSelector, "./")
	if packageSelector != "." && (!strings.HasPrefix(packageSelector, "./") || path.Clean(coveragePath) != coveragePath ||
		coveragePath == ".." || strings.HasPrefix(coveragePath, "../") || strings.Contains(packageSelector, "...") ||
		strings.HasSuffix(packageSelector, "/")) {
		return "", "", false
	}
	if check.CoveragePaths[0] != packageSelector && check.CoveragePaths[0] != coveragePath {
		return "", "", false
	}
	return testName, packageSelector, true
}

func validGoRunnerVersion(value string) bool {
	fields := strings.Fields(value)
	if len(fields) != 4 || fields[0] != "go" || fields[1] != "version" || !strings.HasPrefix(fields[2], "go1.") {
		return false
	}
	version := strings.TrimPrefix(fields[2], "go")
	if strings.HasPrefix(version, ".") || strings.HasSuffix(version, ".") || !strings.Contains(version, ".") {
		return false
	}
	for _, character := range version {
		if (character < '0' || character > '9') && character != '.' {
			return false
		}
	}
	architecture := strings.Split(fields[3], "/")
	if len(architecture) != 2 || architecture[0] == "" || architecture[1] == "" {
		return false
	}
	for _, component := range architecture {
		for _, character := range component {
			if (character < 'a' || character > 'z') && (character < 'A' || character > 'Z') &&
				(character < '0' || character > '9') && character != '_' {
				return false
			}
		}
	}
	return true
}

func validExactGoTestName(value string) bool {
	if len(value) < len("TestX") || len(value) > 256 || !strings.HasPrefix(value, "Test") {
		return false
	}
	for index := 0; index < len(value); index++ {
		character := value[index]
		if (character < 'a' || character > 'z') && (character < 'A' || character > 'Z') &&
			(character < '0' || character > '9') && character != '_' {
			return false
		}
	}
	return true
}

func replayPlanStep(plan task.Plan, id string) (task.PlanStep, *task.PlanVerificationCheck) {
	for _, step := range plan.Steps {
		if step.ID == id {
			return step, step.VerificationCheck
		}
	}
	return task.PlanStep{}, nil
}

func checkKind(check *task.PlanVerificationCheck) task.PlanVerificationCheckKind {
	if check == nil {
		return ""
	}
	return check.Kind
}

func checkBasis(check *task.PlanVerificationCheck) task.PlanVerificationCheckBasis {
	if check == nil {
		return ""
	}
	return check.Basis
}

func checkScopeMode(check *task.PlanVerificationCheck) task.PlanVerificationScopeMode {
	if check == nil {
		return ""
	}
	return check.ScopeMode
}

func checkWorkingDirectory(check *task.PlanVerificationCheck) string {
	if check == nil {
		return ""
	}
	return check.WorkingDirectory
}

func checkCoverage(check *task.PlanVerificationCheck) []string {
	if check == nil {
		return nil
	}
	return append([]string(nil), check.CoveragePaths...)
}

func checkSelectors(check *task.PlanVerificationCheck) []string {
	if check == nil {
		return nil
	}
	return append([]string(nil), check.Selectors...)
}

func checkRequirementIDs(check *task.PlanVerificationCheck) []task.PlanVerificationRequirementID {
	if check == nil {
		return nil
	}
	return append([]task.PlanVerificationRequirementID(nil), check.RequirementIDs...)
}

func checkRequirementSource(check *task.PlanVerificationCheck) *task.PlanVerificationRequirementSource {
	if check == nil || check.RequirementSource == nil {
		return nil
	}
	source := *check.RequirementSource
	if source.WorkspaceRevision != nil {
		revision := *source.WorkspaceRevision
		source.WorkspaceRevision = &revision
	}
	return &source
}

func taskValidationPlanCheckRequirementSourcesVerified(ctx context.Context, tx pgx.Tx, claim app.TaskValidationReviewClaim,
	current taskValidationReplayTask, plan task.Plan, check task.PlanVerificationCheck) (bool, error) {
	if check.Basis == task.PlanVerificationCheckRiskSelected {
		return check.RequirementSource == nil && len(check.RequirementIDs) == 0, nil
	}
	if check.Basis != task.PlanVerificationCheckRequired {
		return false, nil
	}
	if plan.RequirementManifest == nil {
		if check.RequirementSource == nil {
			return false, nil
		}
		return taskValidationRequirementSourceVerified(ctx, tx, claim, current, *check.RequirementSource)
	}
	if check.RequirementSource != nil || len(check.RequirementIDs) == 0 {
		return false, nil
	}
	obligations := make(map[task.PlanVerificationRequirementID]task.PlanVerificationObligation,
		len(plan.RequirementManifest.Obligations))
	for _, obligation := range plan.RequirementManifest.Obligations {
		obligations[obligation.ID] = obligation
	}
	for _, id := range check.RequirementIDs {
		obligation, found := obligations[id]
		if !found {
			return false, nil
		}
		verified, err := taskValidationRequirementSourceVerified(ctx, tx, claim, current, obligation.Source)
		if err != nil || !verified {
			return verified, err
		}
	}
	return true, nil
}

func taskValidationRequirementSourceVerified(ctx context.Context, tx pgx.Tx, claim app.TaskValidationReviewClaim,
	current taskValidationReplayTask, value task.PlanVerificationRequirementSource) (bool, error) {
	source := &value
	switch source.Kind {
	case task.PlanVerificationRequirementUserMessage:
		if !domain.ValidMessageID(source.MessageID) || source.WorkspacePath != "" || source.WorkspaceRevision != nil {
			return false, nil
		}
		var content string
		err := tx.QueryRow(ctx, `SELECT content FROM conversation_messages WHERE id=$1 AND owner_id=$2
AND conversation_id=$3 AND task_id=$4 AND role='user' AND source_kind IN ('task','conversation') AND delivery_status='applied'`,
			source.MessageID, claim.OwnerID, claim.ConversationID, claim.TaskID).Scan(&content)
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("read H07 requirement message source: %w", err)
		}
		digest := sha256.Sum256([]byte(content))
		return hex.EncodeToString(digest[:]) == source.ContentSHA256, nil
	case task.PlanVerificationRequirementProjectFile:
		if current.projectID == "" || current.workspaceID == "" || source.WorkspacePath == "" || source.WorkspaceRevision == nil ||
			!current.checkpointRevision.Valid || *source.WorkspaceRevision > current.checkpointRevision.Int64 || source.MessageID != "" {
			return false, nil
		}
		var digest string
		err := tx.QueryRow(ctx, `SELECT file.sha256 FROM workspace_revision_files file
JOIN workspace_revisions revision ON revision.workspace_id=file.workspace_id AND revision.revision=$3
WHERE file.workspace_id=$1 AND file.file_path=$2 AND file.valid_from_revision<=$3
 AND (file.valid_to_revision IS NULL OR file.valid_to_revision>$3)`, current.workspaceID, source.WorkspacePath,
			*source.WorkspaceRevision).Scan(&digest)
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("read H07 project-file requirement source: %w", err)
		}
		return digest == source.ContentSHA256, nil
	default:
		return false, nil
	}
}

func replayPlanCheckDigests(check task.PlanVerificationCheck) (command, wholeCheck, coverage string, ok bool) {
	checkBytes, err := json.Marshal(check)
	if err != nil {
		return "", "", "", false
	}
	coverageBytes, err := json.Marshal(check.CoveragePaths)
	if err != nil {
		return "", "", "", false
	}
	commandDigest := sha256.Sum256([]byte(check.Command))
	checkDigest := sha256.Sum256(checkBytes)
	coverageDigest := sha256.Sum256(coverageBytes)
	return hex.EncodeToString(commandDigest[:]), hex.EncodeToString(checkDigest[:]), hex.EncodeToString(coverageDigest[:]), true
}

func validReplayDigest(value string) bool {
	if len(value) != sha256.Size*2 || value != string(bytes.ToLower([]byte(value))) {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func validReplayWorkspaceViewID(value string) bool {
	if len(value) != 65 || value[0] != 'v' || value != string(bytes.ToLower([]byte(value))) {
		return false
	}
	_, err := hex.DecodeString(value[1:])
	return err == nil
}

var _ app.TaskValidationReplayEvidenceReader = (*Store)(nil)
