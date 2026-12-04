package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
)

// task_harness_binding.go implements the per-revision Harness binding from
// design section 4: one binding per (task_id, task_revision) carrying the
// requirement list, the allowed resources and the evidence state. The route
// seeds a pending binding in the same transaction that creates the Task; a
// user revision supersedes the old binding; ResolveHarnessBinding re-attests
// coverage against the latest plan of the revision and rejects drifted
// resources on conflict instead of silently adopting the new version.

type harnessBindingSeed struct {
	taskID                          string
	taskRevision                    int64
	intent                          string
	requiredOutputs                 []string
	originMessageID                 string
	originMessageSequence           int64
	authorizationVersion            int64
	projectID                       string
	workspaceID                     string
	workspaceInputRevision          *int64
	workspaceProjectResourceVersion *int64
	contextDigest                   []byte
	attachmentIDs                   []string
	allowedEffects                  []string
}

type harnessBindingRow struct {
	binding      app.HarnessBinding
	requirements []app.HarnessBindingRequirement
	resources    []app.HarnessBindingResource
}

func harnessBindingDigest(binding app.HarnessBinding) (string, error) {
	payload, err := json.Marshal(struct {
		TaskID               string                     `json:"task_id"`
		TaskRevision         int64                      `json:"task_revision"`
		ContractVersion      int                        `json:"contract_version"`
		PolicyVersion        int                        `json:"policy_version"`
		AuthorizationVersion int64                      `json:"authorization_version"`
		Intent               string                     `json:"intent"`
		RequiredOutputs      []string                   `json:"required_outputs"`
		Sources              []app.HarnessBindingSource `json:"sources"`
		AllowedEffects       []string                   `json:"allowed_effects"`
		State                app.HarnessBindingState    `json:"state"`
		OutcomeVersion       int64                      `json:"outcome_version"`
	}{TaskID: binding.TaskID, TaskRevision: binding.TaskRevision, ContractVersion: binding.ContractVersion,
		PolicyVersion: binding.PolicyVersion, AuthorizationVersion: binding.AuthorizationVersion, Intent: binding.Intent,
		RequiredOutputs: binding.RequiredOutputs, Sources: binding.Sources, AllowedEffects: binding.AllowedEffects,
		State: binding.State, OutcomeVersion: binding.OutcomeVersion})
	if err != nil {
		return "", fmt.Errorf("encode harness binding digest: %w", err)
	}
	digest := sha256.Sum256(payload)
	return hex.EncodeToString(digest[:]), nil
}

func harnessBindingSeedSources(seed harnessBindingSeed) []app.HarnessBindingSource {
	sources := []app.HarnessBindingSource{{TargetID: seed.originMessageID, Kind: app.HarnessBindingSourceUserMessage,
		LocatorRef: "current_task_input", ResolvedVersion: fmt.Sprint(seed.originMessageSequence),
		AccessMode: "read", EvidenceMode: "content_digest"}}
	if seed.workspaceID != "" {
		kind := app.HarnessBindingSourceWorkspace
		if seed.projectID != "" {
			kind = app.HarnessBindingSourceProjectWorkspace
		}
		version := ""
		if seed.workspaceInputRevision != nil {
			version = fmt.Sprint(*seed.workspaceInputRevision)
		}
		sources = append(sources, app.HarnessBindingSource{TargetID: seed.workspaceID, Kind: kind,
			LocatorRef: "workspace_input", ResolvedVersion: version, AccessMode: "read", EvidenceMode: "manifest"})
	}
	for _, attachmentID := range seed.attachmentIDs {
		sources = append(sources, app.HarnessBindingSource{TargetID: attachmentID, Kind: app.HarnessBindingSourceAttachment,
			LocatorRef: "client_attachment", AccessMode: "read", EvidenceMode: "slot"})
	}
	return sources
}

func harnessBindingSeedResources(seed harnessBindingSeed) []app.HarnessBindingResource {
	resources := make([]app.HarnessBindingResource, 0, len(seed.attachmentIDs)+1)
	if seed.workspaceID != "" {
		kind := app.HarnessBindingResourceWorkspace
		var version *int64
		if seed.projectID != "" {
			kind = app.HarnessBindingResourceProjectWorkspace
			version = seed.workspaceProjectResourceVersion
		} else {
			version = seed.workspaceInputRevision
		}
		access := "read"
		for _, effect := range seed.allowedEffects {
			if effect == "write" {
				access = "read_write"
			}
		}
		resources = append(resources, app.HarnessBindingResource{Kind: kind, ResourceID: seed.workspaceID,
			AccessMode: access, ResourceVersion: version, ResourceDigest: hex.EncodeToString(seed.contextDigest)})
	}
	for _, attachmentID := range seed.attachmentIDs {
		resources = append(resources, app.HarnessBindingResource{Kind: app.HarnessBindingResourceAttachment,
			ResourceID: attachmentID, AccessMode: "read"})
	}
	return resources
}

func insertHarnessBindingInTx(ctx context.Context, tx pgx.Tx, seed harnessBindingSeed) error {
	if !domain.ValidTaskID(seed.taskID) || seed.taskRevision < 0 || seed.originMessageID == "" ||
		seed.authorizationVersion < 1 {
		return domain.InvalidArgument("task_harness_binding", "harness binding seed is invalid")
	}
	binding := app.HarnessBinding{TaskID: seed.taskID, TaskRevision: seed.taskRevision,
		ContractVersion: app.HarnessBindingContractVersion, PolicyVersion: app.HarnessBindingPolicyVersion,
		AuthorizationVersion: seed.authorizationVersion, Intent: seed.intent,
		RequiredOutputs: append([]string(nil), seed.requiredOutputs...),
		Sources:         harnessBindingSeedSources(seed), AllowedEffects: append([]string(nil), seed.allowedEffects...),
		State: app.HarnessBindingStatePending}
	if binding.RequiredOutputs == nil {
		binding.RequiredOutputs = []string{}
	}
	if binding.AllowedEffects == nil {
		binding.AllowedEffects = []string{}
	}
	digest, err := harnessBindingDigest(binding)
	if err != nil {
		return err
	}
	binding.BindingDigest = digest
	digestBytes, _ := hex.DecodeString(digest)
	requiredOutputs, err := json.Marshal(binding.RequiredOutputs)
	if err != nil {
		return fmt.Errorf("encode harness binding required outputs: %w", err)
	}
	sources, err := json.Marshal(binding.Sources)
	if err != nil {
		return fmt.Errorf("encode harness binding sources: %w", err)
	}
	allowedEffects, err := json.Marshal(binding.AllowedEffects)
	if err != nil {
		return fmt.Errorf("encode harness binding allowed effects: %w", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO task_harness_bindings
(task_id,task_revision,contract_version,policy_version,authorization_version,intent,required_outputs,sources,allowed_effects,state,binding_digest,outcome_version)
VALUES ($1,$2,$3,$4,$5,$6,$7::jsonb,$8::jsonb,$9::jsonb,$10,$11,$12)`, binding.TaskID, binding.TaskRevision,
		binding.ContractVersion, binding.PolicyVersion, binding.AuthorizationVersion, binding.Intent, requiredOutputs,
		sources, allowedEffects, string(binding.State), digestBytes, binding.OutcomeVersion); err != nil {
		return fmt.Errorf("persist harness binding: %w", err)
	}
	for _, resource := range harnessBindingSeedResources(seed) {
		if _, err := tx.Exec(ctx, `INSERT INTO task_harness_binding_resources
(task_id,task_revision,resource_kind,resource_id,access_mode,resource_version,resource_digest)
VALUES ($1,$2,$3,$4,$5,$6,$7)`, seed.taskID, seed.taskRevision, string(resource.Kind), resource.ResourceID,
			resource.AccessMode, resource.ResourceVersion, resource.ResourceDigest); err != nil {
			return fmt.Errorf("persist harness binding resource: %w", err)
		}
	}
	return nil
}

// supersedeHarnessBindingsBeforeRevisionInTx marks every binding older than
// the newly accepted revision as superseded. It runs in the same transaction
// that accepts the revision, so a reconnect can never read old evidence as
// current again, even while the old execution is still stopping.
func supersedeHarnessBindingsBeforeRevisionInTx(ctx context.Context, tx pgx.Tx, taskID string, newDesiredRevision int64) error {
	if !domain.ValidTaskID(taskID) || newDesiredRevision < 1 {
		return domain.InvalidArgument("task_harness_binding", "harness binding supersession revision is invalid")
	}
	if _, err := tx.Exec(ctx, `UPDATE task_harness_bindings SET state='superseded',updated_at=clock_timestamp()
WHERE task_id=$1 AND task_revision<$2 AND state<>'superseded'`, taskID, newDesiredRevision); err != nil {
		return fmt.Errorf("supersede harness bindings before revision: %w", err)
	}
	return nil
}

// ResolveHarnessBinding returns the binding for one Task revision with its
// requirement coverage, bound resources, unresolved goals and blocking
// reason. Coverage is re-attested on every call against the latest plan of
// the revision: a requirement whose source cannot be verified against the
// current facts, or whose acceptance check is missing, is recorded as
// uncovered and blocks the revision. Resource drift is a conflict, never a
// silent adoption: the stored version stays and the resolution reports the
// change as blocking.
func (s *Store) ResolveHarnessBinding(ctx context.Context, taskID string, taskRevision int64) (app.HarnessBindingResolution, error) {
	if ctx == nil || !domain.ValidTaskID(taskID) || taskRevision < 0 {
		return app.HarnessBindingResolution{}, domain.InvalidArgument("task_harness_binding", "harness binding identity is invalid")
	}
	var resolution app.HarnessBindingResolution
	var found bool
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		row, err := readHarnessBindingInTx(ctx, tx, taskID, taskRevision, true)
		if err != nil {
			return err
		}
		if row == nil {
			resolution = app.HarnessBindingResolution{
				Binding: app.HarnessBinding{TaskID: taskID, TaskRevision: taskRevision,
					ContractVersion: app.HarnessBindingContractVersion, PolicyVersion: app.HarnessBindingPolicyVersion,
					State: app.HarnessBindingStateBlocked},
				EvidenceState:  app.HarnessBindingEvidencePending,
				BlockingReason: "harness binding is missing for this task revision",
			}
			return nil
		}
		found = true
		resolution.Binding = row.binding
		resolution.Requirements = row.requirements
		resolution.Resources = row.resources
		if row.binding.State == app.HarnessBindingStateSuperseded {
			resolution.EvidenceState = app.HarnessBindingEvidenceSuperseded
			resolution.BlockingReason = "harness binding was superseded by a later task revision; its evidence must be re-attested under the new revision"
			return nil
		}
		taskRow, err := readHarnessBindingTaskInTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		drift := harnessBindingResourceDrift(ctx, tx, taskRow, row.resources, harnessBindingOriginMessageID(row.binding))
		plan, err := latestTaskPlan(ctx, tx, taskID, taskRevision)
		if err != nil {
			return err
		}
		desired, err := harnessBindingDesiredRequirements(ctx, tx, taskRow, plan)
		if err != nil {
			return err
		}
		var uncovered []string
		for _, requirement := range desired {
			if requirement.CoverageState != app.HarnessBindingRequirementCovered {
				uncovered = append(uncovered, requirement.RequirementID)
			}
		}
		if plan == nil {
			resolution.Requirements = row.requirements
		} else {
			resolution.Requirements = desired
		}
		switch {
		case plan == nil:
			resolution.UnresolvedGoals = append([]string(nil), row.binding.RequiredOutputs...)
		case len(desired) == 0:
			resolution.UnresolvedGoals = append([]string(nil), row.binding.RequiredOutputs...)
		default:
			resolution.UnresolvedGoals = append([]string(nil), uncovered...)
		}
		reasons := make([]string, 0, 2)
		if drift != "" {
			reasons = append(reasons, drift)
		}
		for _, id := range uncovered {
			reasons = append(reasons, "requirement "+id+" is uncovered: its source cannot be verified against the current task facts")
		}
		resolution.BlockingReason = strings.Join(reasons, "; ")
		var state app.HarnessBindingState
		switch {
		case len(reasons) > 0:
			state = app.HarnessBindingStateBlocked
			resolution.EvidenceState = app.HarnessBindingEvidencePending
		case plan == nil || len(desired) == 0 && len(row.binding.RequiredOutputs) > 0:
			state = app.HarnessBindingStatePending
			resolution.EvidenceState = app.HarnessBindingEvidencePending
		default:
			state = app.HarnessBindingStateBound
			resolution.EvidenceState = app.HarnessBindingEvidenceCurrent
		}
		if plan != nil {
			if err := syncHarnessBindingRequirementsInTx(ctx, tx, taskID, taskRevision, desired); err != nil {
				return err
			}
		}
		if state != row.binding.State {
			resolution.Binding.State = state
			digest, err := harnessBindingDigest(resolution.Binding)
			if err != nil {
				return err
			}
			resolution.Binding.BindingDigest = digest
			digestBytes, _ := hex.DecodeString(digest)
			if _, err := tx.Exec(ctx, `UPDATE task_harness_bindings SET state=$3,binding_digest=$4,updated_at=clock_timestamp()
WHERE task_id=$1 AND task_revision=$2 AND state<>'superseded'`, taskID, taskRevision, string(state), digestBytes); err != nil {
				return fmt.Errorf("persist resolved harness binding state: %w", err)
			}
		}
		if resolution.Requirements == nil {
			resolution.Requirements = []app.HarnessBindingRequirement{}
		}
		if resolution.Resources == nil {
			resolution.Resources = []app.HarnessBindingResource{}
		}
		if resolution.UnresolvedGoals == nil {
			resolution.UnresolvedGoals = []string{}
		}
		return nil
	})
	if err != nil {
		return app.HarnessBindingResolution{}, err
	}
	// A missing binding has no stored digest or authorization version; it is
	// a blocking outcome, not a stored binding, so it skips validation.
	if found {
		if err := resolution.Validate(); err != nil {
			return app.HarnessBindingResolution{}, domain.NewError(domain.CodeInvalidState, "stored harness binding resolution is invalid")
		}
	}
	return resolution, nil
}

func harnessBindingOriginMessageID(binding app.HarnessBinding) string {
	for _, source := range binding.Sources {
		if source.Kind == app.HarnessBindingSourceUserMessage {
			return source.TargetID
		}
	}
	return ""
}

func readHarnessBindingInTx(ctx context.Context, tx pgx.Tx, taskID string, taskRevision int64, forUpdate bool) (*harnessBindingRow, error) {
	query := `SELECT contract_version,policy_version,authorization_version,intent,required_outputs,sources,allowed_effects,state,binding_digest,outcome_version
FROM task_harness_bindings WHERE task_id=$1 AND task_revision=$2`
	if forUpdate {
		query += " FOR UPDATE"
	}
	var row harnessBindingRow
	var requiredOutputs, sources, allowedEffects []byte
	var digest []byte
	row.binding.TaskID, row.binding.TaskRevision = taskID, taskRevision
	err := tx.QueryRow(ctx, query, taskID, taskRevision).Scan(&row.binding.ContractVersion, &row.binding.PolicyVersion,
		&row.binding.AuthorizationVersion, &row.binding.Intent, &requiredOutputs, &sources, &allowedEffects,
		&row.binding.State, &digest, &row.binding.OutcomeVersion)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read harness binding: %w", err)
	}
	if len(digest) != sha256.Size {
		return nil, domain.NewError(domain.CodeInvalidState, "stored harness binding digest is invalid")
	}
	row.binding.BindingDigest = hex.EncodeToString(digest)
	if json.Unmarshal(requiredOutputs, &row.binding.RequiredOutputs) != nil ||
		json.Unmarshal(sources, &row.binding.Sources) != nil ||
		json.Unmarshal(allowedEffects, &row.binding.AllowedEffects) != nil {
		return nil, domain.NewError(domain.CodeInvalidState, "stored harness binding is invalid")
	}
	if row.binding.RequiredOutputs == nil {
		row.binding.RequiredOutputs = []string{}
	}
	if row.binding.Sources == nil {
		row.binding.Sources = []app.HarnessBindingSource{}
	}
	if row.binding.AllowedEffects == nil {
		row.binding.AllowedEffects = []string{}
	}
	rows, err := tx.Query(ctx, `SELECT requirement_id,statement,source_kind,source_message_id,source_locator_ref,
source_content_sha256,acceptance_check_id,coverage_state FROM task_harness_binding_requirements
WHERE task_id=$1 AND task_revision=$2 ORDER BY requirement_id`, taskID, taskRevision)
	if err != nil {
		return nil, fmt.Errorf("read harness binding requirements: %w", err)
	}
	row.requirements = []app.HarnessBindingRequirement{}
	for rows.Next() {
		var requirement app.HarnessBindingRequirement
		if err := rows.Scan(&requirement.RequirementID, &requirement.Statement, &requirement.SourceKind,
			&requirement.SourceMessageID, &requirement.SourceLocatorRef, &requirement.SourceContentSHA256,
			&requirement.AcceptanceCheckID, &requirement.CoverageState); err != nil {
			return nil, fmt.Errorf("scan harness binding requirement: %w", err)
		}
		row.requirements = append(row.requirements, requirement)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("iterate harness binding requirements: %w", err)
	}
	rows.Close()
	resourceRows, err := tx.Query(ctx, `SELECT resource_kind,resource_id,access_mode,resource_version,resource_digest
FROM task_harness_binding_resources WHERE task_id=$1 AND task_revision=$2 ORDER BY resource_kind,resource_id`, taskID, taskRevision)
	if err != nil {
		return nil, fmt.Errorf("read harness binding resources: %w", err)
	}
	defer resourceRows.Close()
	row.resources = []app.HarnessBindingResource{}
	for resourceRows.Next() {
		var resource app.HarnessBindingResource
		var version *int64
		if err := resourceRows.Scan(&resource.Kind, &resource.ResourceID, &resource.AccessMode, &version, &resource.ResourceDigest); err != nil {
			return nil, fmt.Errorf("scan harness binding resource: %w", err)
		}
		resource.ResourceVersion = version
		row.resources = append(row.resources, resource)
	}
	if err := resourceRows.Err(); err != nil {
		return nil, fmt.Errorf("iterate harness binding resources: %w", err)
	}
	return &row, nil
}

type harnessBindingTask struct {
	taskID, ownerID, initiatorID, conversationID, projectID, workspaceID string
	workspaceProjectResourceVersion                                      *int64
	inputRevision, checkpointRevision                                    *int64
	contextDigest                                                        []byte
	authVersion                                                          int64
}

func readHarnessBindingTaskInTx(ctx context.Context, tx pgx.Tx, taskID string) (harnessBindingTask, error) {
	row := harnessBindingTask{taskID: taskID}
	err := tx.QueryRow(ctx, `SELECT owner_id,initiator_id,conversation_id,COALESCE(project_id,''),COALESCE(workspace_id,''),
workspace_project_resource_version,input_revision,workspace_checkpoint_revision,COALESCE(context_digest,''::bytea),auth_version
FROM tasks WHERE id=$1`, taskID).Scan(&row.ownerID, &row.initiatorID, &row.conversationID, &row.projectID,
		&row.workspaceID, &row.workspaceProjectResourceVersion, &row.inputRevision, &row.checkpointRevision,
		&row.contextDigest, &row.authVersion)
	if errors.Is(err, pgx.ErrNoRows) {
		return harnessBindingTask{}, missingTaskError()
	}
	if err != nil {
		return harnessBindingTask{}, fmt.Errorf("read Task for harness binding resolution: %w", err)
	}
	return row, nil
}

// harnessBindingResourceDrift re-checks every bound resource against the
// live facts. It reports the first drift as a blocking reason and never
// writes the new version back: the caller must resolve the conflict with a
// new revision instead of adopting the change silently.
func harnessBindingResourceDrift(ctx context.Context, tx pgx.Tx, taskRow harnessBindingTask,
	resources []app.HarnessBindingResource, originMessageID string) string {
	for _, resource := range resources {
		switch resource.Kind {
		case app.HarnessBindingResourceProjectWorkspace:
			if taskRow.projectID == "" {
				return "project workspace resource " + resource.ResourceID + " is no longer bound to a project after binding"
			}
			_, version, err := lockProjectTaskWorkspaceAccess(ctx, tx, taskRow.projectID, taskRow.initiatorID, resource.ResourceID, false)
			if err != nil {
				return "project workspace resource " + resource.ResourceID + " is no longer available after binding"
			}
			if resource.ResourceVersion == nil || version != *resource.ResourceVersion {
				accepted := "unknown"
				if resource.ResourceVersion != nil {
					accepted = fmt.Sprint(*resource.ResourceVersion)
				}
				return "project workspace resource " + resource.ResourceID + " changed after binding (accepted version " + accepted + ", current version " + fmt.Sprint(version) + ")"
			}
		case app.HarnessBindingResourceWorkspace:
			if taskRow.workspaceID != resource.ResourceID || hex.EncodeToString(taskRow.contextDigest) != resource.ResourceDigest {
				return "workspace resource " + resource.ResourceID + " changed after binding"
			}
		case app.HarnessBindingResourceAttachment:
			if originMessageID == "" {
				return "harness binding has no originating message for attachment " + resource.ResourceID
			}
			var bound bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM conversation_attachment_slots
WHERE message_id=$1 AND client_attachment_id=$2)`, originMessageID, resource.ResourceID).Scan(&bound); err != nil || !bound {
				return "attachment resource " + resource.ResourceID + " is no longer bound to the originating message after binding"
			}
		case app.HarnessBindingResourceHost:
			// Host fences own liveness and authorization; the binding only
			// records which Host was selected, it does not re-admit it here.
		}
	}
	return ""
}

// harnessBindingDesiredRequirements builds the requirement list for a
// revision from its latest plan and attests each one. Manifest obligations
// carry their acceptance check from the plan mapping (plan validity already
// requires every obligation to be mapped by exactly one required check).
// Plans without a manifest fall back to their legacy required checks. A
// requirement whose source cannot be verified against the current facts is
// uncovered. The second return value lists goals that have no verifiable
// requirement yet; it is empty once the plan expresses every goal.
func harnessBindingDesiredRequirements(ctx context.Context, tx pgx.Tx, taskRow harnessBindingTask,
	plan *task.Plan) ([]app.HarnessBindingRequirement, error) {
	if plan == nil {
		return []app.HarnessBindingRequirement{}, nil
	}
	checkByRequirement := make(map[task.PlanVerificationRequirementID]string, len(plan.Steps))
	for _, step := range plan.Steps {
		if step.VerificationCheck == nil {
			continue
		}
		for _, id := range step.VerificationCheck.RequirementIDs {
			checkByRequirement[id] = step.ID
		}
	}
	var desired []app.HarnessBindingRequirement
	if plan.RequirementManifest != nil {
		for _, obligation := range plan.RequirementManifest.Obligations {
			requirement := app.HarnessBindingRequirement{RequirementID: string(obligation.ID),
				Statement: obligation.Statement, SourceKind: string(obligation.Source.Kind),
				SourceMessageID: obligation.Source.MessageID, SourceContentSHA256: obligation.Source.ContentSHA256,
				AcceptanceCheckID: checkByRequirement[obligation.ID], CoverageState: app.HarnessBindingRequirementUncovered}
			if obligation.Source.Kind == task.PlanVerificationRequirementProjectFile {
				requirement.SourceLocatorRef = obligation.Source.WorkspacePath
			}
			verified, err := harnessBindingRequirementSourceVerified(ctx, tx, taskRow, obligation.Source)
			if err != nil {
				return nil, err
			}
			if verified && requirement.AcceptanceCheckID != "" {
				requirement.CoverageState = app.HarnessBindingRequirementCovered
			}
			desired = append(desired, requirement)
		}
		return desired, nil
	}
	for _, step := range plan.Steps {
		check := step.VerificationCheck
		if check == nil || check.Basis != task.PlanVerificationCheckRequired || check.RequirementSource == nil {
			continue
		}
		requirement := app.HarnessBindingRequirement{RequirementID: step.ID, Statement: step.Title,
			SourceKind: string(check.RequirementSource.Kind), SourceMessageID: check.RequirementSource.MessageID,
			SourceContentSHA256: check.RequirementSource.ContentSHA256, AcceptanceCheckID: step.ID,
			CoverageState: app.HarnessBindingRequirementUncovered}
		if check.RequirementSource.Kind == task.PlanVerificationRequirementProjectFile {
			requirement.SourceLocatorRef = check.RequirementSource.WorkspacePath
		}
		verified, err := harnessBindingRequirementSourceVerified(ctx, tx, taskRow, *check.RequirementSource)
		if err != nil {
			return nil, err
		}
		if verified {
			requirement.CoverageState = app.HarnessBindingRequirementCovered
		}
		desired = append(desired, requirement)
	}
	return desired, nil
}

// harnessBindingRequirementSourceVerified re-checks a requirement source
// against the current facts with the same semantics as the H07 replay
// verifier: a user message must still belong to this Task and match its
// content digest; a project file must still exist at the pinned revision
// with the same digest.
func harnessBindingRequirementSourceVerified(ctx context.Context, tx pgx.Tx, taskRow harnessBindingTask,
	source task.PlanVerificationRequirementSource) (bool, error) {
	switch source.Kind {
	case task.PlanVerificationRequirementUserMessage:
		if !domain.ValidMessageID(source.MessageID) || source.WorkspacePath != "" || source.WorkspaceRevision != nil {
			return false, nil
		}
		var content string
		err := tx.QueryRow(ctx, `SELECT content FROM conversation_messages WHERE id=$1 AND owner_id=$2
AND conversation_id=$3 AND task_id=$4 AND role='user' AND source_kind IN ('task','conversation') AND delivery_status='applied'`,
			source.MessageID, taskRow.ownerID, taskRow.conversationID, taskRow.taskID).Scan(&content)
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("read harness binding requirement message source: %w", err)
		}
		digest := sha256.Sum256([]byte(content))
		return hex.EncodeToString(digest[:]) == source.ContentSHA256, nil
	case task.PlanVerificationRequirementProjectFile:
		if taskRow.projectID == "" || taskRow.workspaceID == "" || source.WorkspacePath == "" ||
			source.WorkspaceRevision == nil || taskRow.checkpointRevision == nil ||
			*source.WorkspaceRevision > *taskRow.checkpointRevision || source.MessageID != "" {
			return false, nil
		}
		var digest string
		err := tx.QueryRow(ctx, `SELECT file.sha256 FROM workspace_revision_files file
JOIN workspace_revisions revision ON revision.workspace_id=file.workspace_id AND revision.revision=$3
WHERE file.workspace_id=$1 AND file.file_path=$2 AND file.valid_from_revision<=$3
 AND (file.valid_to_revision IS NULL OR file.valid_to_revision>$3)`, taskRow.workspaceID, source.WorkspacePath,
			*source.WorkspaceRevision).Scan(&digest)
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("read harness binding project-file requirement source: %w", err)
		}
		return digest == source.ContentSHA256, nil
	default:
		return false, nil
	}
}

func syncHarnessBindingRequirementsInTx(ctx context.Context, tx pgx.Tx, taskID string, taskRevision int64,
	desired []app.HarnessBindingRequirement) error {
	kept := make([]string, 0, len(desired))
	for _, requirement := range desired {
		kept = append(kept, requirement.RequirementID)
		if _, err := tx.Exec(ctx, `INSERT INTO task_harness_binding_requirements
(task_id,task_revision,requirement_id,statement,source_kind,source_message_id,source_locator_ref,source_content_sha256,acceptance_check_id,coverage_state)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
ON CONFLICT (task_id,task_revision,requirement_id) DO UPDATE SET statement=EXCLUDED.statement,
source_kind=EXCLUDED.source_kind,source_message_id=EXCLUDED.source_message_id,source_locator_ref=EXCLUDED.source_locator_ref,
source_content_sha256=EXCLUDED.source_content_sha256,acceptance_check_id=EXCLUDED.acceptance_check_id,
coverage_state=EXCLUDED.coverage_state,updated_at=clock_timestamp()`,
			taskID, taskRevision, requirement.RequirementID, requirement.Statement, requirement.SourceKind,
			requirement.SourceMessageID, requirement.SourceLocatorRef, requirement.SourceContentSHA256,
			requirement.AcceptanceCheckID, string(requirement.CoverageState)); err != nil {
			return fmt.Errorf("persist harness binding requirement: %w", err)
		}
	}
	if _, err := tx.Exec(ctx, `DELETE FROM task_harness_binding_requirements
WHERE task_id=$1 AND task_revision=$2 AND NOT (requirement_id=ANY($3::text[]))`, taskID, taskRevision, kept); err != nil {
		return fmt.Errorf("remove stale harness binding requirements: %w", err)
	}
	return nil
}

var _ app.HarnessBindingResolver = (*Store)(nil)
