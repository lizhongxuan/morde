package postgres

import (
	"bytes"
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
	"morde/server/internal/domain/hub"
	"morde/server/internal/domain/personal"
	"morde/server/internal/domain/task"
	"morde/server/internal/store/postgres/sqlcgen"
)

func (s *Store) GetCloudDSHTaskPlanReceipt(ctx context.Context, taskID, ownerID, sessionID, callID string) (task.Plan, error) {
	var result task.Plan
	err := s.withTaskSnapshot(ctx, func(tx pgx.Tx) error {
		_, err := taskOwnerIDForActor(ctx, tx, taskID, ownerID, false, false)
		if err != nil {
			return err
		}
		var payload []byte
		err = tx.QueryRow(ctx, `SELECT payload FROM task_events WHERE task_id=$1 AND event_type='task.plan'
AND payload #>> '{detail,call_id}'=$2 ORDER BY sequence DESC LIMIT 1`, taskID, callID).Scan(&payload)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeNotFound, "task plan receipt not found")
		}
		if err != nil {
			return fmt.Errorf("read task plan receipt: %w", err)
		}
		result, err = app.ReadCloudDSHTaskPlanReceipt(payload, taskID, ownerID, sessionID, callID)
		if err != nil {
			return err
		}
		return nil
	})
	return result, err
}

// ResolveCloudDSHTaskPlanRequirementSource resolves a user-message locator
// within the running Task's immutable conversation identity. Project-file
// locators are rejected until this Store can re-read their immutable bytes;
// a model-supplied file digest is not accepted as a substitute.
func (s *Store) ResolveCloudDSHTaskPlanRequirementSource(ctx context.Context, current task.Task,
	source task.PlanVerificationRequirementSource) (task.PlanVerificationRequirementSource, error) {
	if source.Kind == task.PlanVerificationRequirementTaskAttachment {
		return s.resolveCloudDSHTaskPlanTaskAttachmentSource(ctx, current, source)
	}
	if source.Kind == task.PlanVerificationRequirementProjectFile {
		return task.PlanVerificationRequirementSource{}, domain.NewError(domain.CodeUnsupported,
			"project-file requirement source cannot be resolved from immutable Workspace bytes")
	}
	if ctx == nil || !domain.ValidTaskID(current.ID) || !domain.ValidUserID(current.OwnerID) ||
		!domain.ValidConversationID(current.ConversationID) || current.CurrentRevision == nil || current.AgentSessionID == "" ||
		source.Kind != task.PlanVerificationRequirementUserMessage {
		return task.PlanVerificationRequirementSource{}, domain.InvalidArgument("task_plan.requirement_source", "user-message requirement source identity is invalid")
	}
	if source.WorkspacePath != "" || source.WorkspaceRevision != nil ||
		(source.Locator != "" && source.Locator != task.PlanVerificationRequirementCurrentTaskInputLocator) ||
		(source.Locator == task.PlanVerificationRequirementCurrentTaskInputLocator && source.MessageID != "") ||
		(source.Locator == "" && !domain.ValidMessageID(source.MessageID)) {
		return task.PlanVerificationRequirementSource{}, domain.InvalidArgument("task_plan.requirement_source", "user-message requirement source locator is invalid")
	}
	var resolved task.PlanVerificationRequirementSource
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		var ownerID, initiatorID, conversationID, status, agentSessionID string
		var taskRevision int64
		if err := tx.QueryRow(ctx, `SELECT owner_id,initiator_id,conversation_id,current_revision,status,agent_session_id
FROM tasks WHERE id=$1 FOR SHARE`, current.ID).Scan(&ownerID, &initiatorID, &conversationID, &taskRevision, &status, &agentSessionID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.NewError(domain.CodeNotFound, "task plan requirement source Task not found")
			}
			return fmt.Errorf("read task plan requirement source Task: %w", err)
		}
		if ownerID != current.OwnerID || conversationID != current.ConversationID || taskRevision != *current.CurrentRevision ||
			status != string(task.StatusRunning) || agentSessionID != current.AgentSessionID {
			return domain.NewError(domain.CodeConflict, "task plan requirement source Task changed")
		}
		var messageID, content string
		if source.Locator == task.PlanVerificationRequirementCurrentTaskInputLocator {
			var sequence int64
			err := tx.QueryRow(ctx, `SELECT id,content,sequence FROM conversation_messages
WHERE task_id=$1 AND owner_id=$2 AND conversation_id=$3 AND role='user' AND source_kind IN ('task','conversation') AND delivery_status='applied'
ORDER BY sequence ASC,id ASC LIMIT 1 FOR SHARE`, current.ID, current.OwnerID, current.ConversationID).Scan(&messageID, &content, &sequence)
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.NewError(domain.CodeNotFound, "current Task input source is unavailable")
			}
			if err != nil {
				return fmt.Errorf("resolve current Task input source: %w", err)
			}
			// Validate the original routed receipt within the same Task-locked
			// transaction. Only older tasks or direct submissions may rely on
			// message ordering alone.
			current.InitiatorID = initiatorID
			if err := verifyTaskPlanInitialReceipt(ctx, tx, current, messageID, sequence); err != nil {
				return err
			}
		} else {
			err := tx.QueryRow(ctx, `SELECT id,content FROM conversation_messages
WHERE id=$1 AND task_id=$2 AND owner_id=$3 AND conversation_id=$4 AND role='user' AND source_kind IN ('task','conversation') AND delivery_status='applied'
FOR SHARE`, source.MessageID, current.ID, current.OwnerID, current.ConversationID).Scan(&messageID, &content)
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.NewError(domain.CodeNotFound, "user-message requirement source is unavailable to this Task")
			}
			if err != nil {
				return fmt.Errorf("resolve user-message requirement source: %w", err)
			}
		}
		digest := sha256.Sum256([]byte(content))
		resolved = task.PlanVerificationRequirementSource{Kind: task.PlanVerificationRequirementUserMessage,
			MessageID: messageID, ContentSHA256: fmt.Sprintf("%x", digest[:])}
		return nil
	})
	if err != nil {
		return task.PlanVerificationRequirementSource{}, err
	}
	return resolved, nil
}

func (s *Store) resolveCloudDSHTaskPlanTaskAttachmentSource(ctx context.Context, current task.Task,
	source task.PlanVerificationRequirementSource) (task.PlanVerificationRequirementSource, error) {
	if ctx == nil || !domain.ValidTaskID(current.ID) || !domain.ValidUserID(current.OwnerID) ||
		!domain.ValidConversationID(current.ConversationID) || current.CurrentRevision == nil || *current.CurrentRevision < 0 ||
		current.AgentSessionID == "" || source.Locator != task.PlanVerificationRequirementCurrentTaskAttachmentReadLocator ||
		source.HistoryResultToken != "" || source.MessageID != "" || source.WorkspacePath != "" || source.WorkspaceRevision != nil ||
		source.ParentAttachmentID != "" || source.ReadCallID != "" || source.ContentSHA256 != "" ||
		(source.AttachmentPage != nil && (*source.AttachmentPage < 1 || *source.AttachmentPage > task.MaxPlanVerificationAttachmentPage)) ||
		(!personal.ValidPersonalAttachmentID(source.AttachmentID) && !app.ValidProjectConversationAttachmentID(source.AttachmentID)) {
		return task.PlanVerificationRequirementSource{}, domain.InvalidArgument("task_plan.requirement_source", "Task attachment source locator is invalid")
	}
	var resolved task.PlanVerificationRequirementSource
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		var ownerID, conversationID, status, agentSessionID string
		var taskRevision int64
		if err := tx.QueryRow(ctx, `SELECT owner_id,conversation_id,current_revision,status,agent_session_id
FROM tasks WHERE id=$1 FOR SHARE`, current.ID).Scan(&ownerID, &conversationID, &taskRevision, &status, &agentSessionID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.NewError(domain.CodeNotFound, "Task attachment source Task not found")
			}
			return fmt.Errorf("read Task attachment source Task: %w", err)
		}
		if ownerID != current.OwnerID || conversationID != current.ConversationID || taskRevision != *current.CurrentRevision ||
			status != string(task.StatusRunning) || agentSessionID != current.AgentSessionID {
			return domain.NewError(domain.CodeConflict, "Task attachment source Task changed")
		}
		page := ""
		if source.AttachmentPage != nil {
			page = fmt.Sprint(*source.AttachmentPage)
		}
		var payload []byte
		err := tx.QueryRow(ctx, `SELECT e.payload
FROM task_events e
JOIN task_steps st ON st.task_id=e.task_id AND st.id=e.payload->>'step_id'
WHERE e.task_id=$1 AND e.event_type='task.step' AND st.status='succeeded'
 AND st.task_revision=$2 AND st.agent_session_id=$3 AND st.tool_name='morde_read_task_attachment'
 AND e.payload->>'status'='succeeded' AND e.payload #>> '{detail,tool}'='morde_read_task_attachment'
 AND e.payload #>> '{detail,task_revision}'=$2::text AND e.payload #>> '{detail,read_status}'='succeeded'
 AND e.payload #>> '{detail,attachment_id}'=$4 AND COALESCE(e.payload #>> '{detail,pdf_page}','')=$5
 AND e.payload #>> '{detail,call_id}'=st.tool_call_key AND st.tool_call_key<>''
 AND COALESCE(e.payload #>> '{detail,attachment_sha256}','') ~ '^[a-f0-9]{64}$'
ORDER BY e.sequence DESC LIMIT 1 FOR SHARE OF e,st`, current.ID, taskRevision, agentSessionID, source.AttachmentID, page).Scan(&payload)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeNotFound, "no successful current-revision read receipt exists for this Task attachment")
		}
		if err != nil {
			return fmt.Errorf("resolve Task attachment read receipt: %w", err)
		}
		var receipt struct {
			Status string `json:"status"`
			Detail struct {
				TaskRevision       int64  `json:"task_revision"`
				AttachmentID       string `json:"attachment_id"`
				AttachmentSHA256   string `json:"attachment_sha256"`
				ParentAttachmentID string `json:"parent_attachment_id"`
				CallID             string `json:"call_id"`
				PDFPage            *int   `json:"pdf_page"`
			} `json:"detail"`
		}
		if len(payload) == 0 || json.Unmarshal(payload, &receipt) != nil || receipt.Status != "succeeded" ||
			receipt.Detail.TaskRevision != taskRevision || receipt.Detail.AttachmentID != source.AttachmentID ||
			!validPlanDigest(receipt.Detail.AttachmentSHA256) || receipt.Detail.CallID == "" || len(receipt.Detail.CallID) > 256 ||
			(source.AttachmentPage != nil && (receipt.Detail.PDFPage == nil || *receipt.Detail.PDFPage != *source.AttachmentPage)) ||
			(receipt.Detail.ParentAttachmentID != "" && !app.ValidProjectConversationAttachmentID(receipt.Detail.ParentAttachmentID)) ||
			(receipt.Detail.PDFPage != nil && (*receipt.Detail.PDFPage < 1 || *receipt.Detail.PDFPage > task.MaxPlanVerificationAttachmentPage)) {
			return domain.NewError(domain.CodeInvalidState, "stored Task attachment read receipt is invalid")
		}
		resolved = task.PlanVerificationRequirementSource{Kind: task.PlanVerificationRequirementTaskAttachment,
			AttachmentID: receipt.Detail.AttachmentID, AttachmentPage: receipt.Detail.PDFPage,
			ParentAttachmentID: receipt.Detail.ParentAttachmentID, ReadCallID: receipt.Detail.CallID,
			ContentSHA256: receipt.Detail.AttachmentSHA256}
		return nil
	})
	if err != nil {
		return task.PlanVerificationRequirementSource{}, err
	}
	return resolved, nil
}

func validPlanDigest(value string) bool {
	if len(value) != sha256.Size*2 || value != strings.ToLower(value) {
		return false
	}
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded) == sha256.Size
}

func verifyTaskPlanInitialReceipt(ctx context.Context, tx pgx.Tx, current task.Task, messageID string, sequence int64) error {
	var raw []byte
	err := tx.QueryRow(ctx, `SELECT payload->'conversation_context'
FROM task_events WHERE task_id=$1 AND sequence=1`, current.ID).Scan(&raw)
	if err != nil {
		return fmt.Errorf("read Task plan initial receipt: %w", err)
	}
	if len(raw) == 0 {
		return nil
	}
	var manifest taskConversationContextManifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return taskContextSnapshotError("Task plan initial receipt is invalid")
	}
	if manifest.OriginMessageID != "" && (manifest.OriginMessageID != messageID ||
		manifest.OwnerID != current.OwnerID || manifest.InitiatorID != current.InitiatorID ||
		manifest.ConversationID != current.ConversationID) {
		return taskContextSnapshotError("Task plan source does not match its initial receipt")
	}
	return verifyTaskConversationOriginMessage(ctx, tx, current, manifest, sequence)
}

func latestTaskPlan(ctx context.Context, tx pgx.Tx, taskID string, taskRevision int64) (*task.Plan, error) {
	plan, _, err := latestTaskPlanWithSequence(ctx, tx, taskID, taskRevision)
	return plan, err
}

func latestTaskPlanWithSequence(ctx context.Context, tx pgx.Tx, taskID string, taskRevision int64) (*task.Plan, int64, error) {
	var payload []byte
	var planEventSequence int64
	err := tx.QueryRow(ctx, `SELECT sequence,payload FROM task_events WHERE task_id=$1 AND event_type='task.plan'
AND payload #>> '{plan,task_revision}'=$2 ORDER BY sequence DESC LIMIT 1`, taskID, fmt.Sprint(taskRevision)).Scan(&planEventSequence, &payload)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, fmt.Errorf("read latest task plan: %w", err)
	}
	var event appTaskPlanEvent
	if planEventSequence < 1 || len(payload) > 64<<10 || json.Unmarshal(payload, &event) != nil || event.Plan.Validate() != nil ||
		event.Plan.TaskRevision != taskRevision || event.PlanRevision != event.Plan.Revision || event.TaskRevision != taskRevision {
		return nil, 0, domain.NewError(domain.CodeInvalidState, "stored task plan is invalid")
	}
	return &event.Plan, planEventSequence, nil
}

// latestTaskPlanBeforeRevision loads the most recent persisted plan from an
// earlier Task revision. It is descriptive rebase context only; callers must
// not treat its evidence or confirmations as current.
func latestTaskPlanBeforeRevision(ctx context.Context, tx pgx.Tx, taskID string, taskRevision int64) (*task.Plan, int64, error) {
	if taskRevision < 1 {
		return nil, 0, nil
	}
	var payload []byte
	var planEventSequence int64
	err := tx.QueryRow(ctx, `SELECT sequence,payload FROM task_events WHERE task_id=$1 AND event_type='task.plan'
AND (payload #>> '{plan,task_revision}') ~ '^[0-9]+$'
AND (payload #>> '{plan,task_revision}')::numeric < $2
ORDER BY (payload #>> '{plan,task_revision}')::numeric DESC,sequence DESC LIMIT 1`, taskID, taskRevision).Scan(&planEventSequence, &payload)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, fmt.Errorf("read previous Task revision plan: %w", err)
	}
	var event appTaskPlanEvent
	if planEventSequence < 1 || len(payload) > 64<<10 || json.Unmarshal(payload, &event) != nil || event.Plan.Validate() != nil ||
		event.Plan.TaskRevision >= taskRevision || event.PlanRevision != event.Plan.Revision || event.TaskRevision != event.Plan.TaskRevision {
		return nil, 0, domain.NewError(domain.CodeInvalidState, "stored previous Task revision plan is invalid")
	}
	return &event.Plan, planEventSequence, nil
}

type appTaskPlanEvent struct {
	StepID       string    `json:"step_id"`
	Sequence     int64     `json:"sequence"`
	TaskRevision int64     `json:"task_revision"`
	PlanRevision int64     `json:"plan_revision"`
	Plan         task.Plan `json:"plan"`
	Detail       struct {
		CallID               string `json:"call_id"`
		AgentSessionID       string `json:"agent_session_id"`
		Tool                 string `json:"tool"`
		AuthorizationVersion int64  `json:"authorization_version"`
		FingerprintSHA256    string `json:"fingerprint_sha256"`
	} `json:"detail"`
}

const (
	planStepExecutionOperation = "operation"
	planStepExecutionHub       = "hub_operation"
	planStepExecutionMCP       = "mcp_connector"
	planStepExecutionChild     = "child_session"
	planStepExecutionReadTool  = "read_tool"

	planStepReadinessTaskRevisionStale = "task_revision_stale"
	planStepReadinessPlanRevisionStale = "plan_revision_stale"
	planStepReadinessTaskNotRunning    = "task_not_running"
	planStepReadinessAuthorization     = "authorization_unavailable"
	planStepReadinessPlanMissing       = "plan_missing"
	planStepReadinessStepMissing       = "plan_step_missing"
	planStepReadinessMissingBinding    = "dependency_missing_binding"
	planStepReadinessEvidenceMissing   = "execution_evidence_missing"
	planStepReadinessPending           = "execution_not_settled"
	planStepReadinessFailed            = "execution_failed"
	planStepReadinessCancelled         = "execution_cancelled"
	planStepReadinessUnknown           = "execution_unknown"
)

type taskPlanStepExecutionBinding struct {
	kind                 string
	executionID          string
	planStepID           string
	agentSessionID       string
	callID               string
	toolName             string
	connectorID          string
	childStepID          string
	parentStepID         string
	taskStepID           string
	requestDigest        []byte
	resultDigest         []byte
	authorizationVersion int64
}

type taskPlanStepBindingFence struct {
	ownerID              string
	taskID               string
	taskRevision         int64
	planRevision         int64
	authorizationVersion int64
	agentSessionID       string
	agentInstanceID      string
	agentGeneration      int64
	leaseOwner           string
	leaseVersion         int64
	dagContractVersion   int16
	planStepID           string
	plan                 task.Plan
	planTaskStepSequence int64
}

type taskPlanStepBindingRow struct {
	planStepID string
	binding    taskPlanStepExecutionBinding
}

func findCloudDSHTaskPlanEvent(ctx context.Context, tx pgx.Tx, taskID, callID string) ([]byte, bool, error) {
	var payload []byte
	err := tx.QueryRow(ctx, `SELECT payload FROM task_events WHERE task_id=$1 AND event_type='task.plan'
AND payload #>> '{detail,call_id}'=$2 ORDER BY sequence LIMIT 1`, taskID, callID).Scan(&payload)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("find previous task plan call: %w", err)
	}
	return payload, true, nil
}

func validateCloudDSHTaskPlanProgress(ctx context.Context, tx pgx.Tx, current task.Task, progress app.TaskProgress, commit app.CloudDSHTaskPlanCommit) (task.Event, bool, error) {
	if current.ID != commit.TaskID || current.OwnerID != commit.OwnerID || current.ExecutionLocation != "server" ||
		current.AgentSessionID != commit.AgentSessionID || current.Authorization.Version != commit.AuthorizationVersion ||
		progress.ToolCall == nil || progress.ToolCall.TaskRevision != commit.Plan.TaskRevision {
		return task.Event{}, false, domain.NewError(domain.CodeInvalidState, "task plan revision or authorization changed")
	}
	var authorizationValid bool
	if err := tx.QueryRow(ctx, `SELECT auth_kind='schedule_task' OR auth_expires_at > clock_timestamp() FROM tasks WHERE id=$1`, current.ID).Scan(&authorizationValid); err != nil {
		return task.Event{}, false, fmt.Errorf("check task plan authorization expiry: %w", err)
	}
	if !authorizationValid {
		return task.Event{}, false, domain.NewError(domain.CodeUnauthenticated, "task authorization is unavailable")
	}
	if len(progress.Steps) != 1 || app.ValidateCloudDSHTaskPlanEventForStep(progress.Event.Payload, commit,
		progress.Steps[0].ID, progress.Steps[0].Sequence) != nil {
		return task.Event{}, false, domain.NewError(domain.CodeInvalidState, "task plan event step identity changed")
	}
	if priorPayload, found, err := findCloudDSHTaskPlanEvent(ctx, tx, current.ID, commit.CallID); err != nil {
		return task.Event{}, false, err
	} else if found {
		if app.ValidateCloudDSHTaskPlanEvent(priorPayload, commit) != nil {
			return task.Event{}, false, domain.NewError(domain.CodeIdempotencyConflict, "task plan call identity was reused")
		}
		var prior task.Event
		if err := tx.QueryRow(ctx, `SELECT task_id,sequence,event_type,payload,created_at FROM task_events
WHERE task_id=$1 AND event_type='task.plan' AND payload #>> '{detail,call_id}'=$2 ORDER BY sequence LIMIT 1`, current.ID, commit.CallID).
			Scan(&prior.TaskID, &prior.Sequence, &prior.Type, &prior.Payload, &prior.CreatedAt); err != nil {
			return task.Event{}, false, fmt.Errorf("read replayed task plan event: %w", err)
		}
		return prior, true, nil
	}
	var previousRevision int64
	err := tx.QueryRow(ctx, `SELECT COALESCE(MAX((payload #>> '{plan,revision}')::bigint),0) FROM task_events
WHERE task_id=$1 AND event_type='task.plan' AND payload #>> '{plan,task_revision}'=$2`, current.ID, fmt.Sprint(commit.Plan.TaskRevision)).Scan(&previousRevision)
	if err != nil {
		return task.Event{}, false, fmt.Errorf("read prior task plan revision: %w", err)
	}
	if commit.Plan.Revision != previousRevision+1 {
		return task.Event{}, false, domain.NewError(domain.CodeConflict, "task plan revision is stale")
	}
	previousPlan, _, err := latestTaskPlanBeforeRevision(ctx, tx, current.ID, commit.Plan.TaskRevision)
	if err != nil {
		return task.Event{}, false, err
	}
	if err := validateCloudDSHTaskPlanRebaseAgainstPrevious(commit.Plan, previousPlan); err != nil {
		return task.Event{}, false, domain.NewError(domain.CodeInvalidState, "task plan requirement rebase does not match the persisted prior revision")
	}
	if err := validateCloudDSHTaskPlanStageContinuationInTx(ctx, tx, current, commit.Plan); err != nil {
		return task.Event{}, false, err
	}
	return task.Event{}, false, nil
}

func validateCloudDSHTaskPlanRebaseAgainstPrevious(current task.Plan, previous *task.Plan) error {
	if previous == nil || previous.RequirementManifest == nil {
		if current.RequirementRebase != nil {
			return errors.New("task plan has a rebase without a prior requirement manifest")
		}
		return nil
	}
	rebase := current.RequirementRebase
	if rebase == nil || current.RequirementManifest == nil || previous.Validate() != nil || current.TaskRevision <= previous.TaskRevision {
		return errors.New("task plan rebase is missing or invalid")
	}
	digest, err := previous.RequirementManifestDigest()
	if err != nil || digest != previous.RequirementManifest.Digest || rebase.Version != 1 ||
		rebase.PriorTaskRevision != previous.TaskRevision || rebase.PriorPlanRevision != previous.Revision ||
		rebase.PriorManifestSHA256 != digest || len(rebase.Dispositions) != len(previous.RequirementManifest.Obligations) {
		return errors.New("task plan rebase does not match the previous manifest")
	}
	prior := make(map[task.PlanVerificationRequirementID]task.PlanVerificationObligation, len(previous.RequirementManifest.Obligations))
	currentRequirements := make(map[task.PlanVerificationRequirementID]task.PlanVerificationObligation, len(current.RequirementManifest.Obligations))
	for _, obligation := range previous.RequirementManifest.Obligations {
		prior[obligation.ID] = obligation
	}
	for _, obligation := range current.RequirementManifest.Obligations {
		currentRequirements[obligation.ID] = obligation
	}
	seen := make(map[task.PlanVerificationRequirementID]struct{}, len(rebase.Dispositions))
	for _, disposition := range rebase.Dispositions {
		priorObligation, exists := prior[disposition.PriorRequirementID]
		if !exists {
			return errors.New("task plan rebase references an unknown prior requirement")
		}
		if _, exists := seen[disposition.PriorRequirementID]; exists {
			return errors.New("task plan rebase duplicates a prior requirement")
		}
		seen[disposition.PriorRequirementID] = struct{}{}
		if disposition.Action == task.PlanRequirementRebasePreserve || disposition.Action == task.PlanRequirementRebaseReverify {
			for _, targetID := range disposition.CurrentRequirementIDs {
				target, exists := currentRequirements[targetID]
				if !exists || !sameCloudDSHTaskPlanRequirementDefinition(priorObligation, target) {
					return errors.New("preserved task plan requirement changed")
				}
			}
		}
	}
	if len(seen) != len(prior) {
		return errors.New("task plan rebase omits a prior requirement")
	}
	return nil
}

// A pre-manifest plan can carry forward recorded checks with authenticated
// sources. Unknown earlier requirements still cannot be treated as empty.
func taskKeepsLegacyVerification(ctx context.Context, tx pgx.Tx, value task.Task, current, previous *task.Plan) (bool, error) {
	if current == nil || previous == nil || value.CurrentRevision == nil || value.DesiredRevision == nil ||
		*value.CurrentRevision != current.TaskRevision || *value.DesiredRevision != current.TaskRevision ||
		!current.KeepsLegacyVerification(*previous) {
		return false, nil
	}
	claim := app.TaskValidationReviewClaim{TaskID: value.ID, OwnerID: value.OwnerID, InitiatorID: value.InitiatorID,
		ConversationID: value.ConversationID, TaskRevision: current.TaskRevision}
	facts, err := readTaskValidationReplayTask(ctx, tx, claim)
	if err != nil || facts.authVersion != value.Authorization.Version {
		return false, err
	}
	for _, step := range previous.Steps {
		check := step.VerificationCheck
		if check == nil || check.Basis != task.PlanVerificationCheckRequired {
			continue
		}
		source := *check.RequirementSource
		verified, err := taskValidationRequirementSourceVerified(ctx, tx, claim, facts, source)
		if err != nil || !verified {
			return false, err
		}
		if source.Kind == task.PlanVerificationRequirementProjectFile {
			// A changed project rule cannot be carried from an older snapshot.
			if !facts.inputRevision.Valid {
				return false, nil
			}
			source.WorkspaceRevision = &facts.inputRevision.Int64
			verified, err = taskValidationRequirementSourceVerified(ctx, tx, claim, facts, source)
			if err != nil || !verified {
				return false, err
			}
		}
	}
	return true, nil
}

// Recheck prior requirements inside the same transaction that saves a result.
func validateTaskRequirementRebaseForCompletion(ctx context.Context, tx pgx.Tx, taskID, ownerID string,
	taskRevision, authorizationVersion int64) error {
	previous, _, err := latestTaskPlanBeforeRevision(ctx, tx, taskID, taskRevision)
	if err != nil {
		return err
	}
	if previous == nil {
		return nil
	}
	current, eventSequence, err := latestTaskPlanWithSequence(ctx, tx, taskID, taskRevision)
	if err != nil {
		return err
	}
	if current == nil || eventSequence < 1 || current.TaskRevision != taskRevision || current.Validate() != nil {
		return domain.NewError(domain.CodeInvalidState, "current Task requirement plan is unavailable")
	}
	if previous.RequirementManifest != nil {
		if err := validateCloudDSHTaskPlanRebaseAgainstPrevious(*current, previous); err != nil {
			return domain.NewError(domain.CodeInvalidState, "Task requirements have not been rebased from the prior plan")
		}
		confirmed, err := readTaskRequirementRebaseConfirmationsForPlan(ctx, tx, ownerID, taskID,
			authorizationVersion, current, previous, eventSequence)
		if err != nil {
			return err
		}
		review, err := app.BuildTaskRequirementRebaseReview(taskID, ownerID, authorizationVersion,
			current, previous, eventSequence, confirmed)
		if err != nil {
			return err
		}
		for _, disposition := range review.Dispositions {
			if disposition.RequiresConfirmation && !disposition.Confirmed {
				return domain.NewError(domain.CodeInvalidState, "Task requirements need per-item user confirmation before completion")
			}
		}
		return nil
	}
	row, err := sqlcgen.New(tx).GetTask(ctx, sqlcgen.GetTaskParams{ID: taskID, OwnerID: ownerID})
	if err != nil {
		return fmt.Errorf("read current Task for legacy verification: %w", err)
	}
	if carries, err := taskKeepsLegacyVerification(ctx, tx, taskDomain(row), current, previous); err != nil || carries {
		return err
	}
	if current.RequirementManifest == nil {
		return domain.NewError(domain.CodeInvalidState, "legacy Task requirements need a confirmed current manifest")
	}
	digest, err := current.RequirementManifestDigest()
	if err != nil || digest != current.RequirementManifest.Digest {
		return domain.NewError(domain.CodeInvalidState, "current Task requirement manifest is invalid")
	}
	confirmation, found, err := readTaskRequirementManifestConfirmationForPlan(ctx, tx, ownerID, taskID,
		taskRevision, current.Revision, eventSequence, authorizationVersion, digest)
	if err != nil {
		return err
	}
	if !found || !confirmation.RequirementsCompleteAttested || confirmation.AttestedAt == nil {
		return domain.NewError(domain.CodeInvalidState, "legacy Task requirements could not be recovered from known sources")
	}
	return nil
}

func sameCloudDSHTaskPlanRequirementDefinition(left, right task.PlanVerificationObligation) bool {
	return left.Statement == right.Statement && left.Kind == right.Kind && left.ScopeMode == right.ScopeMode &&
		sameCloudDSHTaskPlanStringSet(left.CoveragePaths, right.CoveragePaths) && sameCloudDSHTaskPlanStringSet(left.Selectors, right.Selectors)
}

func sameCloudDSHTaskPlanStringSet(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	values := make(map[string]struct{}, len(left))
	for _, value := range left {
		if _, exists := values[value]; exists {
			return false
		}
		values[value] = struct{}{}
	}
	for _, value := range right {
		if _, exists := values[value]; !exists {
			return false
		}
	}
	return true
}

// BindCloudDSHTaskPlanStepOperation records an existing task_operations row
// against one step in the current persisted plan. Host operation dispatch
// admission uses the same binding logic in its prepared-to-dispatched
// transaction below.
func (s *Store) BindCloudDSHTaskPlanStepOperation(ctx context.Context, current task.Task, planRevision int64,
	planStepID string, toolCall app.TaskToolCallProgress, operation task.Operation) error {
	if ctx == nil {
		return domain.InvalidArgument("task_plan_step.binding", "task plan execution context is invalid")
	}
	return s.WithTx(ctx, func(tx pgx.Tx) error {
		return bindCloudDSHTaskPlanStepOperationInTx(ctx, tx, current, planRevision, planStepID, toolCall, operation)
	})
}

func bindCloudDSHTaskPlanStepOperationInTx(ctx context.Context, tx pgx.Tx, current task.Task, planRevision int64,
	planStepID string, toolCall app.TaskToolCallProgress, operation task.Operation) error {
	if !validPlanStepToolCall(current, planRevision, planStepID, toolCall) ||
		!domain.ValidOperationID(operation.ID) || operation.TaskID != current.ID || operation.TaskRevision == nil ||
		*operation.TaskRevision != toolCall.TaskRevision || operation.CallID != toolCall.CallKey ||
		operation.ToolName != toolCall.ToolName || operation.Key != app.AgentOperationKey(operation.CallID) ||
		len(operation.RequestHash) != 32 {
		return domain.InvalidArgument("task_plan_step.binding", "task plan operation identity is invalid")
	}
	fence, blocked, err := taskPlanStepBindingFenceInTx(ctx, tx, current, planRevision, planStepID,
		toolCall.AuthorizationVersion, true)
	if err != nil {
		return err
	}
	if blocked != "" {
		return taskPlanStepBindingConflict(blocked)
	}
	actor, err := taskPlanOperationActorInTx(ctx, tx, fence, operation.Key)
	if err != nil {
		return err
	}
	if actor != toolCall.AgentSessionID {
		return domain.NewError(domain.CodeUnauthenticated, "task plan operation actor changed")
	}
	binding := taskPlanStepExecutionBinding{kind: planStepExecutionOperation, executionID: operation.ID,
		agentSessionID: actor, callID: toolCall.CallKey, toolName: toolCall.ToolName,
		requestDigest: append([]byte(nil), toolCall.RequestDigest...), authorizationVersion: toolCall.AuthorizationVersion}
	if err := verifyTaskPlanStepExecutionSource(ctx, tx, fence, &binding); err != nil {
		return err
	}
	var existingStepID string
	err = tx.QueryRow(ctx, `SELECT plan_step_id FROM task_plan_step_execution_bindings
WHERE owner_id=$1 AND task_id=$2 AND task_revision=$3 AND plan_revision=$4 AND execution_kind=$5 AND execution_id=$6`,
		fence.ownerID, fence.taskID, fence.taskRevision, fence.planRevision, binding.kind, binding.executionID).Scan(&existingStepID)
	if err == nil {
		return requireExistingTaskPlanStepOperationBindingInTx(ctx, tx, fence, planStepID, binding)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("read task plan operation binding before replay: %w", err)
	}
	ready, reason, err := taskPlanStepDependenciesReadyInTx(ctx, tx, fence, planStepID)
	if err != nil {
		return err
	}
	if !ready {
		return taskPlanStepBindingConflict(reason)
	}
	return persistTaskPlanStepExecutionBindingInTx(ctx, tx, fence, planStepID, binding, operation.Status != task.OperationPrepared)
}

// BindCloudDSHTaskPlanStepMCPConnectorOperation records an existing
// task_mcp_connector_operations row against one step in the current persisted
// plan. MCP operation settlement is always derived from that existing row.
// MCP dispatch now creates the same binding atomically at its prepared to
// dispatched boundary; this adapter remains available for evidence recovery.
func (s *Store) BindCloudDSHTaskPlanStepMCPConnectorOperation(ctx context.Context, current task.Task, planRevision int64,
	planStepID string, toolCall app.TaskToolCallProgress, operation app.MCPConnectorOperation) error {
	if !validPlanStepToolCall(current, planRevision, planStepID, toolCall) ||
		!domain.ValidOperationID(operation.ID) || operation.TaskID != current.ID || operation.OwnerID != current.OwnerID ||
		operation.TaskRevision == nil || *operation.TaskRevision != toolCall.TaskRevision ||
		operation.CallID != toolCall.CallKey || operation.ToolName != toolCall.ToolName ||
		operation.ConnectorID == "" || len(operation.RequestHash) != 32 {
		return domain.InvalidArgument("task_plan_step.binding", "task plan MCP operation identity is invalid")
	}
	binding := taskPlanStepExecutionBinding{kind: planStepExecutionMCP, executionID: operation.ID,
		agentSessionID: toolCall.AgentSessionID, callID: toolCall.CallKey, toolName: toolCall.ToolName,
		connectorID: operation.ConnectorID, requestDigest: append([]byte(nil), toolCall.RequestDigest...),
		authorizationVersion: toolCall.AuthorizationVersion}
	return s.bindCloudDSHTaskPlanStepExecution(ctx, current, planRevision, planStepID, binding)
}

// BindCloudDSHTaskPlanStepChildSession records an existing child Agent Session
// and its spawn identity against one step in the current persisted plan. Child
// creation and binding still need to be wired in one transaction by its caller.
func (s *Store) BindCloudDSHTaskPlanStepChildSession(ctx context.Context, current task.Task, planRevision int64,
	planStepID string, child app.AgentChildSession) error {
	if !validPlanStepIdentity(current, planRevision, planStepID) || child.TaskID != current.ID ||
		child.SessionID == "" || child.ParentSessionID == "" || child.SpawnKey == "" ||
		!domain.ValidStepID(child.Step.ID) || child.Step.TaskID != current.ID || current.Authorization.Version < 1 {
		return domain.InvalidArgument("task_plan_step.binding", "task plan child session identity is invalid")
	}
	binding := taskPlanStepExecutionBinding{kind: planStepExecutionChild, executionID: child.SessionID,
		agentSessionID: child.ParentSessionID, callID: child.SpawnKey, childStepID: child.Step.ID,
		authorizationVersion: current.Authorization.Version}
	return s.bindCloudDSHTaskPlanStepExecution(ctx, current, planRevision, planStepID, binding)
}

// AdmitCloudDSHTaskPlanStepRead records a pending direct read against the
// current plan step before the broker invokes the read tool. Its result digest
// stays NULL until the broker has a successful result and the matching
// task_steps call is durably successful.
func (s *Store) AdmitCloudDSHTaskPlanStepRead(ctx context.Context, current task.Task, planRevision int64,
	planStepID string, toolCall app.TaskToolCallProgress) error {
	if ctx == nil || !validPlanStepToolCall(current, planRevision, planStepID, toolCall) ||
		current.AgentSessionID == "" ||
		current.ExecutionLocation != "server" {
		return domain.InvalidArgument("task_plan_step.read", "task plan read identity is invalid")
	}
	return s.WithTx(ctx, func(tx pgx.Tx) error {
		fence, blocked, err := taskPlanStepBindingFenceInTx(ctx, tx, current, planRevision, planStepID,
			toolCall.AuthorizationVersion, true)
		if err != nil {
			return err
		}
		if blocked != "" {
			return taskPlanStepBindingConflict(blocked)
		}
		if fence.dagContractVersion != 1 && toolCall.AgentSessionID != current.AgentSessionID {
			return domain.NewError(domain.CodeForbidden, "child plan read is unavailable under the original contract")
		}
		ready, reason, err := taskPlanStepDependenciesReadyInTx(ctx, tx, fence, planStepID)
		if err != nil {
			return err
		}
		if !ready {
			return taskPlanStepBindingConflict(reason)
		}
		binding := taskPlanStepExecutionBinding{kind: planStepExecutionReadTool,
			executionID:    taskPlanReadToolExecutionID(toolCall.AgentSessionID, toolCall.CallKey),
			agentSessionID: toolCall.AgentSessionID, callID: toolCall.CallKey, toolName: toolCall.ToolName,
			requestDigest: append([]byte(nil), toolCall.RequestDigest...), authorizationVersion: toolCall.AuthorizationVersion}
		if fence.dagContractVersion == 1 && binding.agentSessionID != fence.agentSessionID {
			if err := requireTaskPlanChildActorInTx(ctx, tx, fence, planStepID, binding); err != nil {
				return err
			}
		}
		var stored taskPlanStepBindingRow
		err = tx.QueryRow(ctx, `SELECT plan_step_id,execution_kind,execution_id,agent_session_id,call_id,tool_name,
connector_id,child_step_id,parent_step_id,request_digest,authorization_version,result_digest,task_step_id
FROM task_plan_step_execution_bindings WHERE owner_id=$1 AND task_id=$2 AND task_revision=$3 AND plan_revision=$4
 AND execution_kind=$5 AND execution_id=$6 FOR UPDATE`, fence.ownerID, fence.taskID, fence.taskRevision,
			fence.planRevision, binding.kind, binding.executionID).Scan(&stored.planStepID, &stored.binding.kind,
			&stored.binding.executionID, &stored.binding.agentSessionID, &stored.binding.callID, &stored.binding.toolName,
			&stored.binding.connectorID, &stored.binding.childStepID, &stored.binding.parentStepID,
			&stored.binding.requestDigest, &stored.binding.authorizationVersion, &stored.binding.resultDigest,
			&stored.binding.taskStepID)
		if err == nil {
			if stored.planStepID != planStepID || !sameTaskPlanStepExecutionBindingIgnoringResult(stored.binding, binding) ||
				(len(stored.binding.resultDigest) != 0 && len(stored.binding.resultDigest) != 32) {
				return domain.NewError(domain.CodeIdempotencyConflict, "task plan read call identity was reused")
			}
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("read existing task plan read binding: %w", err)
		}
		return persistTaskPlanStepExecutionBindingInTx(ctx, tx, fence, planStepID, binding, true)
	})
}

// SettleCloudDSHTaskPlanStepRead records the digest of the exact successful
// result returned by a direct read. It rechecks the current plan and
// dependencies and verifies the existing TaskStep identity in the same
// transaction that stores the result digest.
func (s *Store) SettleCloudDSHTaskPlanStepRead(ctx context.Context, current task.Task, planRevision int64,
	planStepID string, toolCall app.TaskToolCallProgress, resultDigest []byte) error {
	if ctx == nil || !validPlanStepToolCall(current, planRevision, planStepID, toolCall) ||
		current.AgentSessionID == "" ||
		current.ExecutionLocation != "server" || len(resultDigest) != 32 {
		return domain.InvalidArgument("task_plan_step.read", "task plan read settlement is invalid")
	}
	return s.WithTx(ctx, func(tx pgx.Tx) error {
		fence, blocked, err := taskPlanStepBindingFenceInTx(ctx, tx, current, planRevision, planStepID,
			toolCall.AuthorizationVersion, true)
		if err != nil {
			return err
		}
		if blocked != "" {
			return taskPlanStepBindingConflict(blocked)
		}
		if fence.dagContractVersion != 1 && toolCall.AgentSessionID != current.AgentSessionID {
			return domain.NewError(domain.CodeForbidden, "child plan read is unavailable under the original contract")
		}
		ready, reason, err := taskPlanStepDependenciesReadyInTx(ctx, tx, fence, planStepID)
		if err != nil {
			return err
		}
		if !ready {
			return taskPlanStepBindingConflict(reason)
		}
		binding := taskPlanStepExecutionBinding{kind: planStepExecutionReadTool,
			executionID:    taskPlanReadToolExecutionID(toolCall.AgentSessionID, toolCall.CallKey),
			agentSessionID: toolCall.AgentSessionID, callID: toolCall.CallKey, toolName: toolCall.ToolName,
			requestDigest: append([]byte(nil), toolCall.RequestDigest...), resultDigest: append([]byte(nil), resultDigest...),
			authorizationVersion: toolCall.AuthorizationVersion}
		stepID, stepStatus, err := verifyTaskPlanStepReadSource(ctx, tx, fence, binding)
		if err != nil {
			return err
		}
		if stepStatus != string(task.StepSucceeded) {
			return taskPlanStepBindingConflict(taskPlanChildSettlementReason(stepStatus))
		}
		binding.taskStepID = stepID
		var storedPlanStepID string
		var stored taskPlanStepExecutionBinding
		err = tx.QueryRow(ctx, `SELECT plan_step_id,execution_kind,execution_id,agent_session_id,call_id,tool_name,
connector_id,child_step_id,parent_step_id,request_digest,authorization_version,result_digest,task_step_id
FROM task_plan_step_execution_bindings WHERE owner_id=$1 AND task_id=$2 AND task_revision=$3 AND plan_revision=$4
 AND execution_kind=$5 AND execution_id=$6 FOR UPDATE`, fence.ownerID, fence.taskID, fence.taskRevision,
			fence.planRevision, binding.kind, binding.executionID).Scan(&storedPlanStepID, &stored.kind,
			&stored.executionID, &stored.agentSessionID, &stored.callID, &stored.toolName, &stored.connectorID,
			&stored.childStepID, &stored.parentStepID, &stored.requestDigest, &stored.authorizationVersion,
			&stored.resultDigest, &stored.taskStepID)
		if errors.Is(err, pgx.ErrNoRows) {
			return taskPlanStepBindingConflict(planStepReadinessEvidenceMissing)
		}
		if err != nil {
			return fmt.Errorf("read pending task plan read binding: %w", err)
		}
		if storedPlanStepID != planStepID || !sameTaskPlanStepExecutionBindingIgnoringResult(stored, binding) ||
			(stored.taskStepID != "" && stored.taskStepID != stepID) {
			return domain.NewError(domain.CodeIdempotencyConflict, "task plan read call was bound differently")
		}
		if len(stored.resultDigest) > 0 {
			if bytes.Equal(stored.resultDigest, resultDigest) && stored.taskStepID == stepID {
				return nil
			}
			return domain.NewError(domain.CodeIdempotencyConflict, "task plan read result changed after settlement")
		}
		command, err := tx.Exec(ctx, `UPDATE task_plan_step_execution_bindings SET result_digest=$7,task_step_id=$8
WHERE owner_id=$1 AND task_id=$2 AND task_revision=$3 AND plan_revision=$4 AND execution_kind=$5 AND execution_id=$6
			AND plan_step_id=$9 AND result_digest IS NULL AND task_step_id=''`, fence.ownerID, fence.taskID, fence.taskRevision,
			fence.planRevision, binding.kind, binding.executionID, resultDigest, stepID, planStepID)
		if err != nil {
			return fmt.Errorf("settle task plan read binding: %w", err)
		}
		if command.RowsAffected() != 1 {
			return domain.NewError(domain.CodeIdempotencyConflict, "task plan read settlement changed concurrently")
		}
		return nil
	})
}

// CheckCloudDSHTaskPlanStepReadiness derives readiness from durable execution
// rows. PlanStep.Status is intentionally ignored; missing or non-successful
// evidence returns false with a stable reason. It is not a complete execution
// gate until operation admission and child spawn call sites bind atomically.
func (s *Store) CheckCloudDSHTaskPlanStepReadiness(ctx context.Context, current task.Task,
	planRevision int64, planStepID string) (bool, string, error) {
	if ctx == nil || !validPlanStepIdentity(current, planRevision, planStepID) || current.Authorization.Version < 1 {
		return false, "", domain.InvalidArgument("task_plan_step", "task plan step identity is invalid")
	}
	ready := false
	reason := ""
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		fence, blocked, err := taskPlanStepBindingFenceInTx(ctx, tx, current, planRevision, planStepID,
			current.Authorization.Version, false)
		if err != nil {
			return err
		}
		if blocked != "" {
			reason = blocked
			return nil
		}
		ready, reason, err = taskPlanStepDependenciesReadyInTx(ctx, tx, fence, planStepID)
		if err != nil {
			return err
		}
		return nil
	})
	return ready, reason, err
}

func taskPlanStepDependenciesReadyInTx(ctx context.Context, tx pgx.Tx, fence taskPlanStepBindingFence,
	planStepID string) (bool, string, error) {
	for _, dependencyID := range planStepDependencies(fence.plan, planStepID) {
		depFence := fence
		if !planHasStep(fence.plan, dependencyID) {
			if !planHasCarriedStep(fence.plan, dependencyID) {
				return false, planStepReadinessStepMissing, nil
			}
			originFence, found, err := resolveCarriedPlanStepOriginInTx(ctx, tx, fence, dependencyID)
			if err != nil {
				return false, "", err
			}
			if !found {
				return false, planStepReadinessStepMissing, nil
			}
			depFence = originFence
		}
		if depFence.dagContractVersion == 1 {
			ready, reason, err := taskPlanCompletedNodeReadyInTx(ctx, tx, depFence, dependencyID)
			if err != nil || !ready {
				return ready, reason, err
			}
			continue
		}
		bindings, err := loadTaskPlanStepBindings(ctx, tx, depFence, dependencyID)
		if err != nil {
			return false, "", err
		}
		if len(bindings) == 0 {
			return false, planStepReadinessMissingBinding, nil
		}
		for _, binding := range bindings {
			if binding.authorizationVersion != depFence.authorizationVersion {
				return false, planStepReadinessAuthorization, nil
			}
			reason, err := taskPlanStepExecutionSettlementReason(ctx, tx, depFence, binding)
			if err != nil {
				return false, "", err
			}
			if reason != "" {
				return false, reason, nil
			}
		}
	}
	return true, "", nil
}

func planHasCarriedStep(plan task.Plan, stepID string) bool {
	for _, id := range plan.CarriedStepIDs {
		if id == stepID {
			return true
		}
	}
	return false
}

// resolveCarriedPlanStepOriginInTx walks ContinuesPlanRevision backward within
// the same Task revision to locate the originating stage revision that defines
// carriedStepID as an executable step.
func resolveCarriedPlanStepOriginInTx(ctx context.Context, tx pgx.Tx, fence taskPlanStepBindingFence,
	carriedStepID string) (taskPlanStepBindingFence, bool, error) {
	visited := make(map[int64]struct{}, task.MaxPlanStages)
	cursor := fence.plan
	cursorRevision := fence.planRevision
	for depth := 0; depth < task.MaxPlanStages; depth++ {
		if cursor.ContinuesPlanRevision < 1 || cursor.ContinuesPlanRevision >= cursorRevision {
			return taskPlanStepBindingFence{}, false, nil
		}
		nextRevision := cursor.ContinuesPlanRevision
		if _, seen := visited[nextRevision]; seen {
			return taskPlanStepBindingFence{}, false, nil
		}
		visited[nextRevision] = struct{}{}
		priorPlan, priorStepSeq, err := loadCloudDSHTaskPlanAtRevisionInTx(ctx, tx, fence.taskID, fence.ownerID,
			fence.taskRevision, nextRevision, fence.agentSessionID, fence.authorizationVersion)
		if err != nil {
			if domain.CodeOf(err) == domain.CodeNotFound {
				return taskPlanStepBindingFence{}, false, nil
			}
			return taskPlanStepBindingFence{}, false, err
		}
		if planHasStep(priorPlan, carriedStepID) {
			origin := fence
			origin.planRevision = priorPlan.Revision
			origin.plan = priorPlan
			origin.planStepID = carriedStepID
			origin.planTaskStepSequence = priorStepSeq
			return origin, true, nil
		}
		if !planHasCarriedStep(priorPlan, carriedStepID) {
			return taskPlanStepBindingFence{}, false, nil
		}
		cursor = priorPlan
		cursorRevision = priorPlan.Revision
	}
	return taskPlanStepBindingFence{}, false, nil
}

func validateCloudDSHTaskPlanStageContinuationInTx(ctx context.Context, tx pgx.Tx, current task.Task, plan task.Plan) error {
	if plan.ContinuesPlanRevision == 0 {
		return nil
	}
	if plan.StageIndex < 2 || plan.ContinuesPlanRevision >= plan.Revision {
		return domain.InvalidArgument("task_plan.stage", "continued task plan stage metadata is invalid")
	}
	priorPlan, _, err := loadCloudDSHTaskPlanAtRevisionInTx(ctx, tx, current.ID, current.OwnerID,
		plan.TaskRevision, plan.ContinuesPlanRevision, current.AgentSessionID, current.Authorization.Version)
	if err != nil {
		if domain.CodeOf(err) == domain.CodeNotFound {
			return domain.NewError(domain.CodeConflict, "continued task plan revision not found")
		}
		return err
	}
	if priorPlan.StageIndex > 0 && plan.StageIndex <= priorPlan.StageIndex {
		return domain.InvalidArgument("task_plan.stage", "continued task plan stage index must advance past prior stage")
	}
	var dagVersion int16
	if err := tx.QueryRow(ctx, `SELECT COALESCE((SELECT version FROM task_plan_dag_contracts
WHERE task_id=$1 AND owner_id=$2),0)`, current.ID, current.OwnerID).Scan(&dagVersion); err != nil {
		return fmt.Errorf("read task plan DAG contract for stage continuation: %w", err)
	}
	if dagVersion != 0 && dagVersion != 1 {
		return domain.NewError(domain.CodeUnsupported, "task plan DAG contract version is unsupported")
	}
	baseFence := taskPlanStepBindingFence{
		ownerID: current.OwnerID, taskID: current.ID, taskRevision: plan.TaskRevision,
		planRevision: plan.Revision, authorizationVersion: current.Authorization.Version,
		agentSessionID: current.AgentSessionID, agentInstanceID: current.AgentInstanceID,
		agentGeneration: current.AgentGeneration, leaseOwner: current.Lease.Owner,
		leaseVersion: current.Lease.Version, dagContractVersion: dagVersion, plan: plan,
	}
	for _, carriedID := range plan.CarriedStepIDs {
		if !planHasStep(priorPlan, carriedID) && !planHasCarriedStep(priorPlan, carriedID) {
			return domain.InvalidArgument("task_plan.carried_step_ids", "carried step ID does not exist in continued stage")
		}
		originFence, found, err := resolveCarriedPlanStepOriginInTx(ctx, tx, baseFence, carriedID)
		if err != nil {
			return err
		}
		if !found {
			return domain.NewError(domain.CodeConflict, "carried step origin stage is unavailable")
		}
		if dagVersion == 1 {
			ready, reason, err := taskPlanCompletedNodeReadyInTx(ctx, tx, originFence, carriedID)
			if err != nil {
				return err
			}
			if !ready {
				return taskPlanStepBindingConflict(reason)
			}
		} else {
			bindings, err := loadTaskPlanStepBindings(ctx, tx, originFence, carriedID)
			if err != nil {
				return err
			}
			if len(bindings) == 0 {
				return taskPlanStepBindingConflict(planStepReadinessMissingBinding)
			}
			for _, binding := range bindings {
				if binding.authorizationVersion != originFence.authorizationVersion {
					return taskPlanStepBindingConflict(planStepReadinessAuthorization)
				}
				reason, err := taskPlanStepExecutionSettlementReason(ctx, tx, originFence, binding)
				if err != nil {
					return err
				}
				if reason != "" {
					return taskPlanStepBindingConflict(reason)
				}
			}
		}
	}
	return nil
}

func validPlanStepIdentity(current task.Task, planRevision int64, planStepID string) bool {
	return domain.ValidTaskID(current.ID) && domain.ValidUserID(current.OwnerID) && current.CurrentRevision != nil &&
		current.DesiredRevision != nil && *current.CurrentRevision >= 0 && *current.DesiredRevision == *current.CurrentRevision &&
		planRevision > 0 && validTaskPlanStepID(planStepID)
}

func validTaskPlanStepID(value string) bool {
	if value == "" || len(value) > 40 {
		return false
	}
	for index, char := range value {
		if (char >= 'a' && char <= 'z') || (char >= 'A' && char <= 'Z') || (char >= '0' && char <= '9') ||
			(index > 0 && (char == '-' || char == '_')) {
			continue
		}
		return false
	}
	return true
}

func taskPlanReadToolExecutionID(agentSessionID, callID string) string {
	digest := sha256.Sum256([]byte(agentSessionID + "\x00" + callID))
	return fmt.Sprintf("read:%x", digest)
}

func sameTaskPlanStepExecutionBindingIgnoringResult(a, b taskPlanStepExecutionBinding) bool {
	a.resultDigest, b.resultDigest = nil, nil
	a.taskStepID, b.taskStepID = "", ""
	return sameTaskPlanStepExecutionBinding(a, b)
}

func verifyTaskPlanStepReadSource(ctx context.Context, tx pgx.Tx, fence taskPlanStepBindingFence,
	binding taskPlanStepExecutionBinding) (string, string, error) {
	if binding.executionID != taskPlanReadToolExecutionID(binding.agentSessionID, binding.callID) ||
		binding.agentSessionID == "" || (fence.dagContractVersion != 1 && binding.agentSessionID != fence.agentSessionID) ||
		binding.authorizationVersion != fence.authorizationVersion {
		return "", "", taskPlanStepBindingConflict(planStepReadinessEvidenceMissing)
	}
	var taskRevision, sequence int64
	var status, agentSessionID, callID, toolName string
	var stepID string
	var requestDigest []byte
	err := tx.QueryRow(ctx, `SELECT id,COALESCE(task_revision,-1),sequence,status,COALESCE(agent_session_id,''),
COALESCE(tool_call_key,''),COALESCE(tool_name,''),COALESCE(request_digest,''::bytea)
FROM task_steps WHERE task_id=$1 AND agent_session_id=$2 AND task_revision=$3 AND tool_call_key=$4 AND tool_name=$5
FOR SHARE`, fence.taskID, binding.agentSessionID, fence.taskRevision, binding.callID, binding.toolName).
		Scan(&stepID, &taskRevision, &sequence, &status, &agentSessionID, &callID, &toolName, &requestDigest)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", taskPlanStepBindingConflict(planStepReadinessEvidenceMissing)
	}
	if err != nil {
		return "", "", fmt.Errorf("verify task plan read TaskStep identity: %w", err)
	}
	if taskRevision != fence.taskRevision || sequence <= fence.planTaskStepSequence ||
		agentSessionID != binding.agentSessionID || callID != binding.callID || toolName != binding.toolName ||
		!bytes.Equal(requestDigest, binding.requestDigest) || !validTaskPlanStepStatus(status) || !domain.ValidStepID(stepID) ||
		(binding.taskStepID != "" && binding.taskStepID != stepID) {
		return "", "", taskPlanStepBindingConflict(planStepReadinessEvidenceMissing)
	}
	return stepID, status, nil
}

func validPlanStepToolCall(current task.Task, planRevision int64, planStepID string, call app.TaskToolCallProgress) bool {
	return validPlanStepIdentity(current, planRevision, planStepID) && current.ExecutionLocation == "server" &&
		call.AgentSessionID != "" && len(call.AgentSessionID) <= 128 && call.TaskRevision == *current.CurrentRevision &&
		call.AuthorizationVersion > 0 && call.AuthorizationVersion == current.Authorization.Version &&
		call.CallKey != "" && len(call.CallKey) <= 256 && call.ToolName != "" && len(call.ToolName) <= 128 &&
		len(call.RequestDigest) == 32
}

func (s *Store) bindCloudDSHTaskPlanStepExecution(ctx context.Context, current task.Task, planRevision int64,
	planStepID string, binding taskPlanStepExecutionBinding) error {
	if ctx == nil {
		return domain.InvalidArgument("task_plan_step.binding", "task plan execution context is invalid")
	}
	return s.WithTx(ctx, func(tx pgx.Tx) error {
		fence, blocked, err := taskPlanStepBindingFenceInTx(ctx, tx, current, planRevision, planStepID,
			binding.authorizationVersion, true)
		if err != nil {
			return err
		}
		if blocked != "" {
			return taskPlanStepBindingConflict(blocked)
		}
		if err := verifyTaskPlanStepExecutionSource(ctx, tx, fence, &binding); err != nil {
			return err
		}
		return persistTaskPlanStepExecutionBindingInTx(ctx, tx, fence, planStepID, binding, false)
	})
}

// admitCloudDSHTaskPlanStepOperationDispatchInTx gates the side-effect
// boundary. The caller holds the Task row lock and invokes this before
// changing a prepared operation to dispatched, so binding and dispatch are
// committed atomically. Model-provided IDs are only selectors: plan identity,
// operation identity, and dependency settlement are verified from Store rows.
func admitCloudDSHTaskPlanStepOperationDispatchInTx(ctx context.Context, tx pgx.Tx, current task.Task,
	operation task.Operation, planRevision int64, planStepID string) error {
	if current.CurrentRevision == nil || *current.CurrentRevision < 0 || current.DesiredRevision == nil ||
		*current.DesiredRevision != *current.CurrentRevision {
		return taskPlanStepBindingConflict(planStepReadinessTaskRevisionStale)
	}
	if operation.Status == task.OperationPrepared && !app.CloudDSHRequirementRebaseReadOnlyTool(operation.ToolName) {
		if err := requireTaskRequirementRebaseConfirmationsForDispatch(ctx, tx, current); err != nil {
			return err
		}
	}
	if (planRevision == 0) != (planStepID == "") {
		return domain.InvalidArgument("task_plan_step", "task plan step metadata is incomplete")
	}
	plan, err := latestTaskPlan(ctx, tx, current.ID, *current.CurrentRevision)
	if err != nil {
		return err
	}
	if plan == nil {
		if planRevision != 0 || planStepID != "" {
			return taskPlanStepBindingConflict(planStepReadinessPlanMissing)
		}
		return nil
	}
	if planRevision < 1 || planStepID == "" {
		return taskPlanStepBindingConflict(planStepReadinessStepMissing)
	}
	if planRevision != plan.Revision {
		return taskPlanStepBindingConflict(planStepReadinessPlanRevisionStale)
	}
	if operation.TaskRevision == nil || *operation.TaskRevision != *current.CurrentRevision ||
		operation.TaskID != current.ID || operation.CallID == "" ||
		operation.ToolName == "" || len(operation.RequestHash) != 32 {
		return taskPlanStepBindingConflict(planStepReadinessEvidenceMissing)
	}
	toolCall := app.TaskToolCallProgress{AgentSessionID: current.AgentSessionID,
		AuthorizationVersion: current.Authorization.Version, TaskRevision: *operation.TaskRevision,
		CallKey: operation.CallID, ToolName: operation.ToolName, RequestDigest: append([]byte(nil), operation.RequestHash...)}
	if !validPlanStepToolCall(current, planRevision, planStepID, toolCall) {
		return taskPlanStepBindingConflict(planStepReadinessEvidenceMissing)
	}
	fence, blocked, err := taskPlanStepBindingFenceInTx(ctx, tx, current, planRevision, planStepID,
		toolCall.AuthorizationVersion, true)
	if err != nil {
		return err
	}
	if blocked != "" {
		return taskPlanStepBindingConflict(blocked)
	}
	actor, err := taskPlanOperationActorInTx(ctx, tx, fence, operation.Key)
	if err != nil {
		return err
	}
	binding := taskPlanStepExecutionBinding{kind: planStepExecutionOperation, executionID: operation.ID,
		agentSessionID: actor, callID: toolCall.CallKey, toolName: toolCall.ToolName,
		requestDigest: toolCall.RequestDigest, authorizationVersion: toolCall.AuthorizationVersion}
	if err := verifyTaskPlanStepExecutionSource(ctx, tx, fence, &binding); err != nil {
		return err
	}
	if operation.Status == task.OperationPrepared {
		ready, reason, err := taskPlanStepDependenciesReadyInTx(ctx, tx, fence, planStepID)
		if err != nil {
			return err
		}
		if !ready {
			return taskPlanStepBindingConflict(reason)
		}
		return persistTaskPlanStepExecutionBindingInTx(ctx, tx, fence, planStepID, binding, true)
	}
	// Idempotent dispatch retries must find the exact binding committed with
	// the original dispatch. Never create a late binding for an already
	// dispatched operation.
	return requireExistingTaskPlanStepOperationBindingInTx(ctx, tx, fence, planStepID, binding)
}

// admitCloudDSHTaskPlanStepHubOperationDispatchInTx applies the same dependency
// fence to a server Hub command. The durable Hub row and the plan binding are
// committed with the prepared-to-dispatched transition by the caller.
func admitCloudDSHTaskPlanStepHubOperationDispatchInTx(ctx context.Context, tx pgx.Tx, current task.Task,
	operation app.TaskHubOperation) error {
	if current.CurrentRevision == nil || *current.CurrentRevision < 0 || current.DesiredRevision == nil ||
		*current.DesiredRevision != *current.CurrentRevision {
		return taskPlanStepBindingConflict(planStepReadinessTaskRevisionStale)
	}
	if current.ID != operation.TaskID || current.OwnerID != operation.OwnerID || operation.Action != hub.ActionCommand ||
		(operation.PlanRevision == 0) != (operation.PlanStepID == "") {
		return taskPlanStepBindingConflict(planStepReadinessEvidenceMissing)
	}
	plan, err := latestTaskPlan(ctx, tx, current.ID, *current.CurrentRevision)
	if err != nil {
		return err
	}
	if plan == nil {
		if operation.PlanRevision != 0 || operation.PlanStepID != "" || operation.PlanTaskRevision != 0 ||
			operation.AgentSessionID != "" || operation.CallID != "" || len(operation.ToolCallDigest) != 0 {
			return taskPlanStepBindingConflict(planStepReadinessPlanMissing)
		}
		return nil
	}
	if operation.PlanRevision < 1 || operation.PlanStepID == "" {
		return taskPlanStepBindingConflict(planStepReadinessStepMissing)
	}
	if operation.PlanRevision != plan.Revision {
		return taskPlanStepBindingConflict(planStepReadinessPlanRevisionStale)
	}
	if operation.PlanTaskRevision != *current.CurrentRevision || operation.CallID == "" ||
		operation.Key != app.AgentOperationKey(operation.CallID) || len(operation.ToolCallDigest) != sha256.Size ||
		operation.ToolName == "" {
		return taskPlanStepBindingConflict(planStepReadinessEvidenceMissing)
	}
	toolCall := app.TaskToolCallProgress{AgentSessionID: operation.AgentSessionID,
		AuthorizationVersion: operation.TaskAuthorizationVersion, TaskRevision: operation.PlanTaskRevision,
		CallKey: operation.CallID, ToolName: operation.ToolName,
		RequestDigest: append([]byte(nil), operation.ToolCallDigest...)}
	if !validPlanStepToolCall(current, operation.PlanRevision, operation.PlanStepID, toolCall) {
		return taskPlanStepBindingConflict(planStepReadinessEvidenceMissing)
	}
	fence, blocked, err := taskPlanStepBindingFenceInTx(ctx, tx, current, operation.PlanRevision, operation.PlanStepID,
		toolCall.AuthorizationVersion, true)
	if err != nil {
		return err
	}
	if blocked != "" {
		return taskPlanStepBindingConflict(blocked)
	}
	binding := taskPlanStepExecutionBinding{kind: planStepExecutionHub, executionID: operation.Key,
		planStepID: operation.PlanStepID, agentSessionID: toolCall.AgentSessionID, callID: toolCall.CallKey, toolName: toolCall.ToolName,
		requestDigest: toolCall.RequestDigest, authorizationVersion: toolCall.AuthorizationVersion}
	if err := verifyTaskPlanStepExecutionSource(ctx, tx, fence, &binding); err != nil {
		return err
	}
	if operation.Status == task.OperationPrepared {
		ready, reason, err := taskPlanStepDependenciesReadyInTx(ctx, tx, fence, operation.PlanStepID)
		if err != nil {
			return err
		}
		if !ready {
			return taskPlanStepBindingConflict(reason)
		}
		return persistTaskPlanStepExecutionBindingInTx(ctx, tx, fence, operation.PlanStepID, binding, true)
	}
	return requireExistingTaskPlanStepOperationBindingInTx(ctx, tx, fence, operation.PlanStepID, binding)
}

// admitCloudDSHInternalFileEvidenceReadDispatchInTx admits the Runtime's
// read-only Workspace verification operation only when it names exact durable
// successful file_write sources. If a plan exists, every source must already
// be bound and settled under the current plan revision. This operation itself
// is not a model-selected plan step and receives no plan binding.
func admitCloudDSHInternalFileEvidenceReadDispatchInTx(s *Store, ctx context.Context, tx pgx.Tx, current task.Task,
	operation task.Operation, sources []app.OperationEvidenceSource) error {
	if current.CurrentRevision == nil || *current.CurrentRevision < 0 || current.DesiredRevision == nil ||
		*current.DesiredRevision != *current.CurrentRevision {
		return taskPlanStepBindingConflict(planStepReadinessTaskRevisionStale)
	}
	if operation.Status != task.OperationPrepared && operation.Status != task.OperationDispatched {
		return domain.NewError(domain.CodeInvalidState, "internal file evidence operation is not prepared or replayable")
	}
	if !validInternalFileEvidenceOperationKey(operation.Key, operation.WorkspaceID, operation.BindingVersion) ||
		operation.HostID != current.HostID || current.WorkspaceID != operation.WorkspaceID ||
		operation.WorkspaceID == "" || operation.BindingVersion < 1 || current.InputRevision == nil ||
		current.WorkspaceCheckpointRevision == nil ||
		!sameTaskInputRevision(operation.InputRevision, current.InputRevision) ||
		!sameTaskInputRevision(operation.WorkspaceCheckpointRevision, current.WorkspaceCheckpointRevision) {
		return taskPlanStepBindingConflict(planStepReadinessEvidenceMissing)
	}
	requestHash, err := app.FileEvidenceReadRequestHash(operation.Key, sources)
	if err != nil || !bytes.Equal(operation.RequestHash, requestHash[:]) {
		return idempotencyConflict()
	}
	plan, err := latestTaskPlan(ctx, tx, current.ID, *current.CurrentRevision)
	if err != nil {
		return err
	}
	seenSourceKeys := make(map[string]struct{}, len(sources))
	for _, source := range sources {
		if source.WorkspaceID != operation.WorkspaceID || source.BindingVersion != operation.BindingVersion {
			return taskPlanStepBindingConflict(planStepReadinessEvidenceMissing)
		}
		if _, exists := seenSourceKeys[source.OperationKey]; exists {
			return taskPlanStepBindingConflict(planStepReadinessEvidenceMissing)
		}
		seenSourceKeys[source.OperationKey] = struct{}{}
		sourceOperation, err := s.loadOperationByKey(ctx, tx, current.ID, source.OperationKey)
		if errors.Is(err, pgx.ErrNoRows) {
			return taskPlanStepBindingConflict(planStepReadinessEvidenceMissing)
		}
		if err != nil {
			return fmt.Errorf("read file evidence source operation: %w", err)
		}
		if sourceOperation.TaskID != current.ID || sourceOperation.HostID != current.HostID ||
			sourceOperation.TaskRevision == nil || *sourceOperation.TaskRevision != *current.CurrentRevision ||
			sourceOperation.CallID != source.CallID || sourceOperation.ToolName != "file_write" ||
			sourceOperation.WorkspaceID != source.WorkspaceID || sourceOperation.BindingVersion != source.BindingVersion ||
			!bytes.Equal(sourceOperation.RequestHash, source.RequestHash) || sourceOperation.Result != source.Result ||
			sourceOperation.Status != task.OperationSucceeded ||
			!sameTaskInputRevision(sourceOperation.InputRevision, current.InputRevision) ||
			!sameTaskInputRevision(sourceOperation.WorkspaceCheckpointRevision, current.WorkspaceCheckpointRevision) {
			return taskPlanStepBindingConflict(planStepReadinessEvidenceMissing)
		}
		if plan == nil {
			continue
		}
		var binding taskPlanStepExecutionBinding
		var planStepID, attemptID string
		err = tx.QueryRow(ctx, `SELECT plan_step_id,agent_session_id,call_id,tool_name,request_digest,authorization_version,COALESCE(attempt_id,'')
FROM task_plan_step_execution_bindings
WHERE owner_id=$1 AND task_id=$2 AND task_revision=$3 AND plan_revision=$4
 AND execution_kind=$5 AND execution_id=$6`, current.OwnerID, current.ID, *current.CurrentRevision, plan.Revision,
			planStepExecutionOperation, sourceOperation.ID).Scan(&planStepID, &binding.agentSessionID, &binding.callID,
			&binding.toolName, &binding.requestDigest, &binding.authorizationVersion, &attemptID)
		if errors.Is(err, pgx.ErrNoRows) {
			return taskPlanStepBindingConflict(planStepReadinessEvidenceMissing)
		}
		if err != nil {
			return fmt.Errorf("read current plan binding for file evidence source: %w", err)
		}
		binding.kind = planStepExecutionOperation
		binding.executionID = sourceOperation.ID
		if binding.agentSessionID == "" || binding.callID != source.CallID ||
			binding.toolName != "file_write" || binding.authorizationVersion != current.Authorization.Version ||
			!bytes.Equal(binding.requestDigest, source.RequestHash) {
			return taskPlanStepBindingConflict(planStepReadinessEvidenceMissing)
		}
		fence, blocked, err := taskPlanStepBindingFenceInTx(ctx, tx, current, plan.Revision, planStepID,
			binding.authorizationVersion, true)
		if err != nil {
			return err
		}
		if blocked != "" {
			return taskPlanStepBindingConflict(blocked)
		}
		if binding.agentSessionID != current.AgentSessionID {
			if err := requireTaskPlanChildFileEvidenceActorInTx(ctx, tx, fence, planStepID, attemptID, binding); err != nil {
				return err
			}
		}
		if err := verifyTaskPlanStepExecutionSource(ctx, tx, fence, &binding); err != nil {
			return err
		}
		settlement, err := taskPlanStepExecutionSettlementReason(ctx, tx, fence, binding)
		if err != nil {
			return err
		}
		if settlement != "" {
			return taskPlanStepBindingConflict(settlement)
		}
	}
	return nil
}

// requireTaskPlanChildFileEvidenceActorInTx verifies that a file_write source
// bound to a non-root session belongs to an authorized delegated child session
// of the current Task revision, plan step and active/completed Attempt.
func requireTaskPlanChildFileEvidenceActorInTx(ctx context.Context, tx pgx.Tx, fence taskPlanStepBindingFence,
	planStepID, attemptID string, binding taskPlanStepExecutionBinding) error {
	if binding.agentSessionID == "" || binding.agentSessionID == fence.agentSessionID ||
		(fence.dagContractVersion == 1 && attemptID == "") {
		return taskPlanStepBindingConflict(planStepReadinessEvidenceMissing)
	}
	var allowed bool
	if fence.dagContractVersion == 1 {
		err := tx.QueryRow(ctx, `SELECT EXISTS (
SELECT 1 FROM task_agent_sessions child
JOIN task_steps child_step ON child_step.task_id=child.task_id AND child_step.id=child.step_id
JOIN task_plan_step_execution_bindings delegated ON delegated.owner_id=child.owner_id AND delegated.task_id=child.task_id
 AND delegated.execution_kind='child_session' AND delegated.execution_id=child.session_id
JOIN task_plan_node_attempts attempt ON attempt.attempt_id=delegated.attempt_id
WHERE child.task_id=$1 AND child.owner_id=$2 AND child.session_id=$3 AND child.parent_session_id=$4
 AND child.task_revision=$5 AND child.cancel_requested_at IS NULL AND child.allowed_tools ? 'file_write'
 AND child_step.status IN ('running','succeeded')
 AND delegated.agent_session_id=$4 AND delegated.task_revision=$5 AND delegated.plan_revision=$6
 AND delegated.plan_step_id=$7 AND delegated.authorization_version=$8 AND delegated.attempt_id=$9
 AND attempt.owner_id=$2 AND attempt.task_id=$1 AND attempt.task_revision=$5 AND attempt.plan_revision=$6
 AND attempt.plan_step_id=$7 AND attempt.agent_session_id=$4 AND attempt.authorization_version=$8
 AND attempt.state IN ('prepared','running','succeeded'))`,
			fence.taskID, fence.ownerID, binding.agentSessionID, fence.agentSessionID, fence.taskRevision,
			fence.planRevision, planStepID, fence.authorizationVersion, attemptID).Scan(&allowed)
		if err != nil {
			return fmt.Errorf("verify child file evidence actor: %w", err)
		}
	} else {
		err := tx.QueryRow(ctx, `SELECT EXISTS (
SELECT 1 FROM task_agent_sessions child
JOIN task_steps child_step ON child_step.task_id=child.task_id AND child_step.id=child.step_id
JOIN task_plan_step_execution_bindings delegated ON delegated.owner_id=child.owner_id AND delegated.task_id=child.task_id
 AND delegated.execution_kind='child_session' AND delegated.execution_id=child.session_id
WHERE child.task_id=$1 AND child.owner_id=$2 AND child.session_id=$3 AND child.parent_session_id=$4
 AND child.task_revision=$5 AND child.cancel_requested_at IS NULL AND child.allowed_tools ? 'file_write'
 AND child_step.status IN ('running','succeeded')
 AND delegated.agent_session_id=$4 AND delegated.task_revision=$5 AND delegated.plan_revision=$6
 AND delegated.plan_step_id=$7 AND delegated.authorization_version=$8)`,
			fence.taskID, fence.ownerID, binding.agentSessionID, fence.agentSessionID, fence.taskRevision,
			fence.planRevision, planStepID, fence.authorizationVersion).Scan(&allowed)
		if err != nil {
			return fmt.Errorf("verify legacy child file evidence actor: %w", err)
		}
	}
	if !allowed {
		return taskPlanStepBindingConflict(planStepReadinessEvidenceMissing)
	}
	return nil
}

func validInternalFileEvidenceOperationKey(operationKey, workspaceID string, bindingVersion int64) bool {
	if !strings.HasPrefix(operationKey, "agent:verify:v2:") || !domain.ValidWorkspaceID(workspaceID) || bindingVersion < 1 {
		return false
	}
	suffix := fmt.Sprintf(":%s:%d", workspaceID, bindingVersion)
	if !strings.HasSuffix(operationKey, suffix) {
		return false
	}
	stepID := strings.TrimSuffix(strings.TrimPrefix(operationKey, "agent:verify:v2:"), suffix)
	return domain.ValidStepID(stepID)
}

func requireExistingTaskPlanStepOperationBindingInTx(ctx context.Context, tx pgx.Tx, fence taskPlanStepBindingFence,
	planStepID string, binding taskPlanStepExecutionBinding) error {
	var stored taskPlanStepBindingRow
	err := tx.QueryRow(ctx, `SELECT plan_step_id,execution_kind,execution_id,agent_session_id,call_id,tool_name,
connector_id,child_step_id,parent_step_id,request_digest,authorization_version,result_digest,task_step_id
FROM task_plan_step_execution_bindings WHERE owner_id=$1 AND task_id=$2 AND task_revision=$3 AND plan_revision=$4
 AND execution_kind=$5 AND execution_id=$6`, fence.ownerID, fence.taskID, fence.taskRevision, fence.planRevision,
		binding.kind, binding.executionID).Scan(&stored.planStepID, &stored.binding.kind, &stored.binding.executionID,
		&stored.binding.agentSessionID, &stored.binding.callID, &stored.binding.toolName, &stored.binding.connectorID,
		&stored.binding.childStepID, &stored.binding.parentStepID, &stored.binding.requestDigest,
		&stored.binding.authorizationVersion, &stored.binding.resultDigest, &stored.binding.taskStepID)
	if errors.Is(err, pgx.ErrNoRows) {
		return taskPlanStepBindingConflict(planStepReadinessEvidenceMissing)
	}
	if err != nil {
		return fmt.Errorf("read existing task plan step operation binding: %w", err)
	}
	if stored.planStepID != planStepID || !sameTaskPlanStepExecutionBinding(stored.binding, binding) {
		return domain.NewError(domain.CodeIdempotencyConflict, "task plan step operation was bound differently")
	}
	return nil
}

func persistTaskPlanStepExecutionBindingInTx(ctx context.Context, tx pgx.Tx, fence taskPlanStepBindingFence,
	planStepID string, binding taskPlanStepExecutionBinding, dispatched bool) error {
	attemptID, err := claimTaskPlanNodeAttemptInTx(ctx, tx, fence, planStepID, binding, dispatched)
	if err != nil {
		return err
	}
	var attemptValue any
	if attemptID != "" {
		attemptValue = attemptID
	}
	_, err = tx.Exec(ctx, `INSERT INTO task_plan_step_execution_bindings
(owner_id,task_id,task_revision,plan_revision,plan_step_id,execution_kind,execution_id,agent_session_id,call_id,
 tool_name,connector_id,child_step_id,parent_step_id,request_digest,authorization_version,attempt_id)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16) ON CONFLICT DO NOTHING`,
		fence.ownerID, fence.taskID, fence.taskRevision, fence.planRevision, fence.planStepID,
		binding.kind, binding.executionID, binding.agentSessionID, binding.callID, binding.toolName,
		binding.connectorID, binding.childStepID, binding.parentStepID, binding.requestDigest, binding.authorizationVersion, attemptValue)
	if err != nil {
		return fmt.Errorf("persist task plan step execution binding: %w", err)
	}
	var stored taskPlanStepBindingRow
	var storedAttemptID *string
	err = tx.QueryRow(ctx, `SELECT plan_step_id,execution_kind,execution_id,agent_session_id,call_id,tool_name,
connector_id,child_step_id,parent_step_id,request_digest,authorization_version,result_digest,task_step_id,attempt_id
FROM task_plan_step_execution_bindings WHERE owner_id=$1 AND task_id=$2 AND task_revision=$3 AND plan_revision=$4
 AND execution_kind=$5 AND execution_id=$6`, fence.ownerID, fence.taskID, fence.taskRevision, fence.planRevision,
		binding.kind, binding.executionID).Scan(&stored.planStepID, &stored.binding.kind, &stored.binding.executionID,
		&stored.binding.agentSessionID, &stored.binding.callID, &stored.binding.toolName, &stored.binding.connectorID,
		&stored.binding.childStepID, &stored.binding.parentStepID, &stored.binding.requestDigest,
		&stored.binding.authorizationVersion, &stored.binding.resultDigest, &stored.binding.taskStepID, &storedAttemptID)
	if err != nil {
		return fmt.Errorf("read persisted task plan step execution binding: %w", err)
	}
	if stored.planStepID != planStepID || !sameTaskPlanStepExecutionBinding(stored.binding, binding) {
		return domain.NewError(domain.CodeIdempotencyConflict, "task plan step execution was bound differently")
	}
	if storedAttemptID != nil && *storedAttemptID != attemptID {
		return domain.NewError(domain.CodeIdempotencyConflict, "task plan execution was bound to a different attempt")
	}
	if storedAttemptID == nil && attemptID != "" {
		if _, err := tx.Exec(ctx, `UPDATE task_plan_step_execution_bindings SET attempt_id=$7
WHERE owner_id=$1 AND task_id=$2 AND task_revision=$3 AND plan_revision=$4 AND execution_kind=$5
 AND execution_id=$6 AND attempt_id IS NULL`, fence.ownerID, fence.taskID, fence.taskRevision, fence.planRevision,
			binding.kind, binding.executionID, attemptID); err != nil {
			return fmt.Errorf("bind historical task plan execution to attempt: %w", err)
		}
	}
	return nil
}

func taskPlanStepBindingConflict(reason string) error {
	err := domain.NewError(domain.CodeConflict, "task plan step execution evidence is stale or incomplete")
	err.Details["reason"] = reason
	return err
}

func taskPlanStepBindingFenceInTx(ctx context.Context, tx pgx.Tx, current task.Task, planRevision int64,
	planStepID string, authorizationVersion int64, forUpdate bool) (taskPlanStepBindingFence, string, error) {
	if !validPlanStepIdentity(current, planRevision, planStepID) || authorizationVersion < 1 {
		return taskPlanStepBindingFence{}, "", domain.InvalidArgument("task_plan_step", "task plan step identity is invalid")
	}
	lock := "FOR SHARE"
	if forUpdate {
		lock = "FOR UPDATE"
	}
	var lockedID string
	if err := tx.QueryRow(ctx, `SELECT id FROM tasks WHERE id=$1 AND owner_id=$2 `+lock, current.ID, current.OwnerID).Scan(&lockedID); errors.Is(err, pgx.ErrNoRows) {
		return taskPlanStepBindingFence{}, "", missingTaskError()
	} else if err != nil {
		return taskPlanStepBindingFence{}, "", fmt.Errorf("lock task for plan step binding: %w", err)
	}
	row, err := sqlcgen.New(tx).GetTask(ctx, sqlcgen.GetTaskParams{ID: current.ID, OwnerID: current.OwnerID})
	if errors.Is(err, pgx.ErrNoRows) {
		return taskPlanStepBindingFence{}, "", missingTaskError()
	}
	if err != nil {
		return taskPlanStepBindingFence{}, "", fmt.Errorf("load task for plan step binding: %w", err)
	}
	if row.CurrentRevision != *current.CurrentRevision || row.DesiredRevision != *current.DesiredRevision ||
		row.CurrentRevision != row.DesiredRevision {
		return taskPlanStepBindingFence{}, planStepReadinessTaskRevisionStale, nil
	}
	if row.Status != string(task.StatusRunning) || current.Status != task.StatusRunning {
		return taskPlanStepBindingFence{}, planStepReadinessTaskNotRunning, nil
	}
	if row.AuthVersion != authorizationVersion || current.Authorization.Version != authorizationVersion {
		return taskPlanStepBindingFence{}, planStepReadinessAuthorization, nil
	}
	var dagVersion int16
	if err := tx.QueryRow(ctx, `SELECT COALESCE((SELECT version FROM task_plan_dag_contracts
WHERE task_id=$1 AND owner_id=$2),0)`, current.ID, current.OwnerID).Scan(&dagVersion); err != nil {
		return taskPlanStepBindingFence{}, "", fmt.Errorf("read task plan DAG contract: %w", err)
	}
	if dagVersion != 0 && dagVersion != 1 {
		return taskPlanStepBindingFence{}, "", domain.NewError(domain.CodeUnsupported, "task plan DAG contract version is unsupported")
	}
	if dagVersion == 1 && (row.AgentSessionID != current.AgentSessionID || row.AgentInstanceID != current.AgentInstanceID ||
		row.AgentGeneration != current.AgentGeneration || row.AgentInstanceID == "" || row.AgentGeneration < 1) {
		return taskPlanStepBindingFence{}, planStepReadinessTaskRevisionStale, nil
	}
	if err := requireCurrentLease(ctx, tx, row, current.Lease.Owner, current.Lease.Version); err != nil {
		return taskPlanStepBindingFence{}, planStepReadinessTaskNotRunning, nil
	}
	authorized, err := requireCurrentTaskAuthorization(ctx, tx, row)
	if err != nil {
		return taskPlanStepBindingFence{}, "", err
	}
	if !authorized {
		return taskPlanStepBindingFence{}, planStepReadinessAuthorization, nil
	}
	plan, planTaskStepSequence, err := currentCloudDSHTaskPlanForStep(ctx, tx, current.ID, current.OwnerID,
		row.CurrentRevision, planRevision, current.AgentSessionID, authorizationVersion)
	if domain.CodeOf(err) == domain.CodeNotFound {
		return taskPlanStepBindingFence{}, planStepReadinessPlanMissing, nil
	}
	if domain.CodeOf(err) == domain.CodeConflict {
		return taskPlanStepBindingFence{}, planStepReadinessPlanRevisionStale, nil
	}
	if err != nil {
		return taskPlanStepBindingFence{}, "", err
	}
	if !planHasStep(plan, planStepID) {
		return taskPlanStepBindingFence{}, planStepReadinessStepMissing, nil
	}
	return taskPlanStepBindingFence{ownerID: current.OwnerID, taskID: current.ID,
		taskRevision: row.CurrentRevision, planRevision: planRevision, authorizationVersion: authorizationVersion,
		agentSessionID: current.AgentSessionID, agentInstanceID: row.AgentInstanceID, agentGeneration: row.AgentGeneration,
		leaseOwner: row.LeaseOwner, leaseVersion: row.LeaseVersion, dagContractVersion: dagVersion,
		planStepID: planStepID, plan: plan, planTaskStepSequence: planTaskStepSequence}, "", nil
}

func currentCloudDSHTaskPlanForStep(ctx context.Context, tx pgx.Tx, taskID, ownerID string, taskRevision, planRevision int64,
	agentSessionID string, authorizationVersion int64) (task.Plan, int64, error) {
	var payload []byte
	err := tx.QueryRow(ctx, `SELECT payload FROM task_events WHERE task_id=$1 AND event_type='task.plan'
 AND payload #>> '{plan,task_revision}'=$2 ORDER BY sequence DESC LIMIT 1`, taskID, fmt.Sprint(taskRevision)).Scan(&payload)
	if errors.Is(err, pgx.ErrNoRows) {
		return task.Plan{}, 0, domain.NewError(domain.CodeNotFound, "task plan not found")
	}
	if err != nil {
		return task.Plan{}, 0, fmt.Errorf("read current task plan for step binding: %w", err)
	}
	var event appTaskPlanEvent
	if len(payload) > 64<<10 || json.Unmarshal(payload, &event) != nil || event.Plan.Validate() != nil ||
		event.StepID == "" || event.Sequence < 1 || event.TaskRevision != taskRevision ||
		event.Plan.TaskRevision != taskRevision || event.PlanRevision != event.Plan.Revision {
		return task.Plan{}, 0, domain.NewError(domain.CodeInvalidState, "stored task plan is invalid")
	}
	if event.PlanRevision != planRevision {
		return task.Plan{}, 0, domain.NewError(domain.CodeConflict, "task plan revision is stale")
	}
	commit := app.CloudDSHTaskPlanCommit{TaskID: taskID, OwnerID: ownerID, AgentSessionID: event.Detail.AgentSessionID,
		AuthorizationVersion: event.Detail.AuthorizationVersion, CallID: event.Detail.CallID, Plan: event.Plan,
		FingerprintSHA256: event.Detail.FingerprintSHA256}
	if event.Detail.Tool != "morde_task_plan_update" || event.Detail.AgentSessionID != agentSessionID ||
		event.Detail.AuthorizationVersion != authorizationVersion ||
		app.ValidateCloudDSHTaskPlanEventForStep(payload, commit, event.StepID, event.Sequence) != nil {
		return task.Plan{}, 0, domain.NewError(domain.CodeInvalidState, "stored task plan event identity is invalid")
	}
	var sequence, stepTaskRevision int64
	var stepAgentSessionID, stepCallID, stepToolName string
	var stepRequestDigest []byte
	if err := tx.QueryRow(ctx, `SELECT sequence,COALESCE(agent_session_id,''),COALESCE(task_revision,-1),
COALESCE(tool_call_key,''),COALESCE(tool_name,''),COALESCE(request_digest,''::bytea)
FROM task_steps WHERE task_id=$1 AND id=$2`, taskID, event.StepID).Scan(&sequence, &stepAgentSessionID,
		&stepTaskRevision, &stepCallID, &stepToolName, &stepRequestDigest); errors.Is(err, pgx.ErrNoRows) {
		return task.Plan{}, 0, domain.NewError(domain.CodeInvalidState, "stored task plan step event is missing")
	} else if err != nil {
		return task.Plan{}, 0, fmt.Errorf("read task plan event step sequence: %w", err)
	}
	if sequence != event.Sequence || stepAgentSessionID != event.Detail.AgentSessionID || stepTaskRevision != taskRevision ||
		stepCallID != event.Detail.CallID || stepToolName != event.Detail.Tool || len(stepRequestDigest) != 32 {
		return task.Plan{}, 0, domain.NewError(domain.CodeInvalidState, "stored task plan event step identity changed")
	}
	return event.Plan, sequence, nil
}

func loadCloudDSHTaskPlanAtRevisionInTx(ctx context.Context, tx pgx.Tx, taskID, ownerID string,
	taskRevision, planRevision int64, agentSessionID string, authorizationVersion int64) (task.Plan, int64, error) {
	if planRevision < 1 {
		return task.Plan{}, 0, domain.InvalidArgument("task_plan", "plan revision must be positive")
	}
	var payload []byte
	err := tx.QueryRow(ctx, `SELECT payload FROM task_events WHERE task_id=$1 AND event_type='task.plan'
 AND payload #>> '{plan,task_revision}'=$2 AND payload #>> '{plan,revision}'=$3
ORDER BY sequence DESC LIMIT 1`, taskID, fmt.Sprint(taskRevision), fmt.Sprint(planRevision)).Scan(&payload)
	if errors.Is(err, pgx.ErrNoRows) {
		return task.Plan{}, 0, domain.NewError(domain.CodeNotFound, "task plan revision not found")
	}
	if err != nil {
		return task.Plan{}, 0, fmt.Errorf("read task plan at revision %d: %w", planRevision, err)
	}
	var event appTaskPlanEvent
	if len(payload) > 64<<10 || json.Unmarshal(payload, &event) != nil || event.Plan.Validate() != nil ||
		event.StepID == "" || event.Sequence < 1 || event.TaskRevision != taskRevision ||
		event.Plan.TaskRevision != taskRevision || event.PlanRevision != planRevision || event.Plan.Revision != planRevision {
		return task.Plan{}, 0, domain.NewError(domain.CodeInvalidState, "stored task plan revision is invalid")
	}
	commit := app.CloudDSHTaskPlanCommit{TaskID: taskID, OwnerID: ownerID, AgentSessionID: event.Detail.AgentSessionID,
		AuthorizationVersion: event.Detail.AuthorizationVersion, CallID: event.Detail.CallID, Plan: event.Plan,
		FingerprintSHA256: event.Detail.FingerprintSHA256}
	if event.Detail.Tool != "morde_task_plan_update" || event.Detail.AgentSessionID != agentSessionID ||
		event.Detail.AuthorizationVersion != authorizationVersion ||
		app.ValidateCloudDSHTaskPlanEventForStep(payload, commit, event.StepID, event.Sequence) != nil {
		return task.Plan{}, 0, domain.NewError(domain.CodeInvalidState, "stored task plan revision event identity is invalid")
	}
	var sequence, stepTaskRevision int64
	var stepAgentSessionID, stepCallID, stepToolName string
	var stepRequestDigest []byte
	if err := tx.QueryRow(ctx, `SELECT sequence,COALESCE(agent_session_id,''),COALESCE(task_revision,-1),
COALESCE(tool_call_key,''),COALESCE(tool_name,''),COALESCE(request_digest,''::bytea)
FROM task_steps WHERE task_id=$1 AND id=$2`, taskID, event.StepID).Scan(&sequence, &stepAgentSessionID,
		&stepTaskRevision, &stepCallID, &stepToolName, &stepRequestDigest); errors.Is(err, pgx.ErrNoRows) {
		return task.Plan{}, 0, domain.NewError(domain.CodeInvalidState, "stored task plan revision step event is missing")
	} else if err != nil {
		return task.Plan{}, 0, fmt.Errorf("read task plan revision step sequence: %w", err)
	}
	if sequence != event.Sequence || stepAgentSessionID != event.Detail.AgentSessionID || stepTaskRevision != taskRevision ||
		stepCallID != event.Detail.CallID || stepToolName != event.Detail.Tool || len(stepRequestDigest) != 32 {
		return task.Plan{}, 0, domain.NewError(domain.CodeInvalidState, "stored task plan revision step identity changed")
	}
	return event.Plan, sequence, nil
}

func planHasStep(plan task.Plan, stepID string) bool {
	for _, step := range plan.Steps {
		if step.ID == stepID {
			return true
		}
	}
	return false
}

func planStepDependencies(plan task.Plan, stepID string) []string {
	for _, step := range plan.Steps {
		if step.ID == stepID {
			return step.DependsOn
		}
	}
	return nil
}

func verifyTaskPlanStepExecutionSource(ctx context.Context, tx pgx.Tx, fence taskPlanStepBindingFence,
	binding *taskPlanStepExecutionBinding) error {
	switch binding.kind {
	case planStepExecutionOperation:
		var status, callID, toolName, agentSessionID, stepCallID, stepToolName, stepStatus string
		var taskRevision, stepTaskRevision, stepSequence int64
		var requestDigest, operationRequestDigest []byte
		err := tx.QueryRow(ctx, `SELECT op.status,COALESCE(op.task_revision,-1),COALESCE(op.call_id,''),
COALESCE(op.tool_name,''),COALESCE(step.agent_session_id,''),COALESCE(step.task_revision,-1),
COALESCE(step.tool_call_key,''),COALESCE(step.tool_name,''),COALESCE(step.request_digest,''::bytea),op.request_hash,step.sequence,step.status
FROM task_operations op JOIN tasks task ON task.id=op.task_id AND task.owner_id=$2
JOIN task_steps step ON step.task_id=op.task_id AND step.agent_session_id=$3
 AND step.task_revision=op.task_revision AND step.tool_call_key=op.call_id AND step.tool_name=op.tool_name
WHERE op.id=$1 AND op.task_id=$4
FOR SHARE OF op,step`, binding.executionID, fence.ownerID, binding.agentSessionID, fence.taskID).
			Scan(&status, &taskRevision, &callID, &toolName, &agentSessionID, &stepTaskRevision, &stepCallID,
				&stepToolName, &requestDigest, &operationRequestDigest, &stepSequence, &stepStatus)
		if errors.Is(err, pgx.ErrNoRows) {
			return taskPlanStepBindingConflict(planStepReadinessEvidenceMissing)
		}
		if err != nil {
			return fmt.Errorf("verify task plan operation identity: %w", err)
		}
		if taskRevision != fence.taskRevision || stepTaskRevision != fence.taskRevision || callID != binding.callID ||
			toolName != binding.toolName || agentSessionID != binding.agentSessionID || stepCallID != binding.callID ||
			stepToolName != binding.toolName || !bytes.Equal(requestDigest, binding.requestDigest) ||
			!bytes.Equal(operationRequestDigest, binding.requestDigest) ||
			stepSequence <= fence.planTaskStepSequence || !validTaskPlanOperationStatus(status) || !validTaskPlanStepStatus(stepStatus) {
			return taskPlanStepBindingConflict(planStepReadinessEvidenceMissing)
		}
	case planStepExecutionHub:
		var status, action, agentSessionID, callID, toolName, stepAgentSessionID, stepCallID, stepToolName, stepStatus, stepID string
		var taskRevision, planRevision, stepTaskRevision, stepSequence int64
		var planStepID string
		var toolCallDigest, stepRequestDigest []byte
		err := tx.QueryRow(ctx, `SELECT op.status,op.action,op.plan_task_revision,op.plan_revision,op.plan_step_id,
op.agent_session_id,op.call_id,op.tool_name,op.tool_call_digest,step.id,step.task_revision,step.status,
step.agent_session_id,step.tool_call_key,step.tool_name,step.request_digest,step.sequence
FROM task_hub_operations op JOIN tasks task ON task.id=op.task_id AND task.owner_id=op.owner_id
JOIN task_steps step ON step.task_id=op.task_id AND step.agent_session_id=op.agent_session_id
 AND step.task_revision=op.plan_task_revision AND step.tool_call_key=op.call_id AND step.tool_name=op.tool_name
WHERE op.owner_id=$1 AND op.task_id=$2 AND op.operation_key=$3
FOR SHARE OF op,step`, fence.ownerID, fence.taskID, binding.executionID).Scan(&status, &action, &taskRevision,
			&planRevision, &planStepID, &agentSessionID, &callID, &toolName, &toolCallDigest, &stepID,
			&stepTaskRevision, &stepStatus, &stepAgentSessionID, &stepCallID, &stepToolName, &stepRequestDigest, &stepSequence)
		if errors.Is(err, pgx.ErrNoRows) {
			return taskPlanStepBindingConflict(planStepReadinessEvidenceMissing)
		}
		if err != nil {
			return fmt.Errorf("verify task plan Hub operation identity: %w", err)
		}
		if binding.executionID != app.AgentOperationKey(binding.callID) || action != "command" ||
			taskRevision != fence.taskRevision || planRevision != fence.planRevision || planStepID != binding.planStepID ||
			agentSessionID != binding.agentSessionID || callID != binding.callID || toolName != binding.toolName ||
			!bytes.Equal(toolCallDigest, binding.requestDigest) || stepTaskRevision != fence.taskRevision ||
			stepAgentSessionID != binding.agentSessionID || stepCallID != binding.callID || stepToolName != binding.toolName ||
			!bytes.Equal(stepRequestDigest, binding.requestDigest) || stepSequence <= fence.planTaskStepSequence ||
			!domain.ValidStepID(stepID) || !validTaskPlanOperationStatus(status) || !validTaskPlanStepStatus(stepStatus) {
			return taskPlanStepBindingConflict(planStepReadinessEvidenceMissing)
		}
	case planStepExecutionMCP:
		var status, callID, toolName, connectorID, agentSessionID, stepCallID, stepToolName, stepStatus string
		var taskRevision, stepTaskRevision, stepSequence int64
		var requestDigest, operationRequestDigest []byte
		err := tx.QueryRow(ctx, `SELECT op.status,COALESCE(op.task_revision,-1),COALESCE(op.call_id,''),op.tool_name,
	COALESCE(op.connector_id,'builtin:' || op.builtin_service),COALESCE(step.agent_session_id,''),COALESCE(step.task_revision,-1),COALESCE(step.tool_call_key,''),
COALESCE(step.tool_name,''),COALESCE(step.request_digest,''::bytea),op.request_hash,step.sequence,step.status
FROM task_mcp_connector_operations op JOIN tasks task ON task.id=op.task_id AND task.owner_id=op.owner_id
JOIN task_steps step ON step.task_id=op.task_id AND step.agent_session_id=$3
 AND step.task_revision=op.task_revision AND step.tool_call_key=op.call_id AND step.tool_name=op.tool_name
WHERE op.id=$1 AND op.task_id=$4 AND op.owner_id=$2
FOR SHARE OF op,step`, binding.executionID, fence.ownerID, binding.agentSessionID, fence.taskID).
			Scan(&status, &taskRevision, &callID, &toolName, &connectorID, &agentSessionID, &stepTaskRevision,
				&stepCallID, &stepToolName, &requestDigest, &operationRequestDigest, &stepSequence, &stepStatus)
		if errors.Is(err, pgx.ErrNoRows) {
			return taskPlanStepBindingConflict(planStepReadinessEvidenceMissing)
		}
		if err != nil {
			return fmt.Errorf("verify task plan MCP operation identity: %w", err)
		}
		if taskRevision != fence.taskRevision || stepTaskRevision != fence.taskRevision || callID != binding.callID ||
			toolName != binding.toolName || connectorID != binding.connectorID || agentSessionID != binding.agentSessionID ||
			stepCallID != binding.callID || stepToolName != binding.toolName || !bytes.Equal(requestDigest, binding.requestDigest) ||
			!bytes.Equal(operationRequestDigest, binding.requestDigest) ||
			stepSequence <= fence.planTaskStepSequence || !validTaskPlanOperationStatus(status) || !validTaskPlanStepStatus(stepStatus) {
			return taskPlanStepBindingConflict(planStepReadinessEvidenceMissing)
		}
	case planStepExecutionChild:
		var taskRevision, stepSequence int64
		var parentSessionID, spawnKey, childStepID, parentStepID, stepStatus string
		var requestDigest []byte
		err := tx.QueryRow(ctx, `SELECT child.task_revision,child.parent_session_id,child.spawn_key,child.step_id,
COALESCE(parent.step_id,''),child.request_hash,step.sequence,step.status
FROM task_agent_sessions child JOIN task_agent_sessions parent ON parent.task_id=child.task_id
 AND parent.owner_id=child.owner_id AND parent.session_id=child.parent_session_id
JOIN task_steps step ON step.task_id=child.task_id AND step.id=child.step_id
WHERE child.task_id=$1 AND child.owner_id=$2 AND child.session_id=$3 AND child.parent_session_id=$4
 AND child.spawn_key=$5
FOR SHARE OF child,parent,step`, fence.taskID, fence.ownerID, binding.executionID, binding.agentSessionID, binding.callID).
			Scan(&taskRevision, &parentSessionID, &spawnKey, &childStepID, &parentStepID, &requestDigest,
				&stepSequence, &stepStatus)
		if errors.Is(err, pgx.ErrNoRows) {
			return taskPlanStepBindingConflict(planStepReadinessEvidenceMissing)
		}
		if err != nil {
			return fmt.Errorf("verify task plan child identity: %w", err)
		}
		if taskRevision != fence.taskRevision || parentSessionID != binding.agentSessionID || spawnKey != binding.callID ||
			childStepID != binding.childStepID || len(requestDigest) != 32 ||
			stepSequence <= fence.planTaskStepSequence || !validTaskPlanStepStatus(stepStatus) {
			return taskPlanStepBindingConflict(planStepReadinessEvidenceMissing)
		}
		binding.parentStepID = parentStepID
		binding.requestDigest = requestDigest
	case planStepExecutionReadTool:
		if binding.connectorID != "" || binding.childStepID != "" || binding.parentStepID != "" ||
			binding.toolName == "" || len(binding.requestDigest) != 32 || len(binding.resultDigest) != 32 ||
			binding.taskStepID == "" {
			return taskPlanStepBindingConflict(planStepReadinessEvidenceMissing)
		}
		_, stepStatus, err := verifyTaskPlanStepReadSource(ctx, tx, fence, *binding)
		if err != nil {
			return err
		}
		if stepStatus != string(task.StepSucceeded) {
			return taskPlanStepBindingConflict(taskPlanChildSettlementReason(stepStatus))
		}
	default:
		return domain.InvalidArgument("task_plan_step.binding", "task plan execution kind is invalid")
	}
	return nil
}

func validTaskPlanOperationStatus(status string) bool {
	switch status {
	case string(task.OperationPrepared), string(task.OperationDispatched), string(task.OperationSucceeded),
		string(task.OperationFailed), string(task.OperationCancelled), string(task.OperationUnknown):
		return true
	default:
		return false
	}
}

func validTaskPlanStepStatus(status string) bool {
	switch status {
	case string(task.StepQueued), string(task.StepRunning), string(task.StepWaitingUser), string(task.StepSucceeded),
		string(task.StepFailed), string(task.StepUnknown), string(task.StepCancelled):
		return true
	default:
		return false
	}
}

func sameTaskPlanStepExecutionBinding(a, b taskPlanStepExecutionBinding) bool {
	return a.kind == b.kind && a.executionID == b.executionID && a.agentSessionID == b.agentSessionID &&
		a.callID == b.callID && a.toolName == b.toolName && a.connectorID == b.connectorID &&
		a.childStepID == b.childStepID && a.parentStepID == b.parentStepID &&
		bytes.Equal(a.requestDigest, b.requestDigest) && bytes.Equal(a.resultDigest, b.resultDigest) &&
		a.taskStepID == b.taskStepID &&
		a.authorizationVersion == b.authorizationVersion
}

func loadTaskPlanStepBindings(ctx context.Context, tx pgx.Tx, fence taskPlanStepBindingFence,
	planStepID string) ([]taskPlanStepExecutionBinding, error) {
	return loadTaskPlanStepAttemptBindings(ctx, tx, fence, planStepID, "")
}

func loadTaskPlanStepAttemptBindings(ctx context.Context, tx pgx.Tx, fence taskPlanStepBindingFence,
	planStepID, attemptID string) ([]taskPlanStepExecutionBinding, error) {
	rows, err := tx.Query(ctx, `SELECT plan_step_id,execution_kind,execution_id,agent_session_id,call_id,tool_name,connector_id,
child_step_id,parent_step_id,request_digest,authorization_version,result_digest,task_step_id
FROM task_plan_step_execution_bindings WHERE owner_id=$1 AND task_id=$2 AND task_revision=$3 AND plan_revision=$4
 AND plan_step_id=$5 AND ($6='' OR attempt_id=$6) ORDER BY execution_kind,execution_id`, fence.ownerID, fence.taskID, fence.taskRevision,
		fence.planRevision, planStepID, attemptID)
	if err != nil {
		return nil, fmt.Errorf("load task plan step execution bindings: %w", err)
	}
	defer rows.Close()
	bindings := make([]taskPlanStepExecutionBinding, 0)
	for rows.Next() {
		var value taskPlanStepExecutionBinding
		if err := rows.Scan(&value.planStepID, &value.kind, &value.executionID, &value.agentSessionID, &value.callID, &value.toolName,
			&value.connectorID, &value.childStepID, &value.parentStepID, &value.requestDigest,
			&value.authorizationVersion, &value.resultDigest, &value.taskStepID); err != nil {
			return nil, fmt.Errorf("scan task plan step execution binding: %w", err)
		}
		bindings = append(bindings, value)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate task plan step execution bindings: %w", err)
	}
	return bindings, nil
}

func taskPlanStepExecutionSettlementReason(ctx context.Context, tx pgx.Tx, fence taskPlanStepBindingFence,
	binding taskPlanStepExecutionBinding) (string, error) {
	switch binding.kind {
	case planStepExecutionOperation:
		var operationStatus, stepStatus, callID, toolName, agentSessionID, stepCallID, stepToolName string
		var taskRevision, stepTaskRevision, stepSequence int64
		var requestDigest, operationRequestDigest []byte
		err := tx.QueryRow(ctx, `SELECT op.status,COALESCE(op.task_revision,-1),COALESCE(op.call_id,''),
COALESCE(op.tool_name,''),COALESCE(step.agent_session_id,''),COALESCE(step.task_revision,-1),
COALESCE(step.tool_call_key,''),COALESCE(step.tool_name,''),COALESCE(step.request_digest,''::bytea),op.request_hash,step.sequence,step.status
FROM task_operations op JOIN tasks task ON task.id=op.task_id AND task.owner_id=$2
JOIN task_steps step ON step.task_id=op.task_id AND step.agent_session_id=$3
 AND step.task_revision=op.task_revision AND step.tool_call_key=op.call_id AND step.tool_name=op.tool_name
WHERE op.id=$1 AND op.task_id=$4`, binding.executionID, fence.ownerID, binding.agentSessionID,
			fence.taskID).Scan(&operationStatus, &taskRevision, &callID, &toolName, &agentSessionID,
			&stepTaskRevision, &stepCallID, &stepToolName, &requestDigest, &operationRequestDigest, &stepSequence, &stepStatus)
		if errors.Is(err, pgx.ErrNoRows) {
			return planStepReadinessEvidenceMissing, nil
		}
		if err != nil {
			return "", fmt.Errorf("read task plan operation settlement: %w", err)
		}
		if taskRevision != fence.taskRevision || stepTaskRevision != fence.taskRevision || callID != binding.callID ||
			toolName != binding.toolName || agentSessionID != binding.agentSessionID || stepCallID != binding.callID ||
			stepToolName != binding.toolName || !bytes.Equal(requestDigest, binding.requestDigest) ||
			!bytes.Equal(operationRequestDigest, binding.requestDigest) ||
			stepSequence <= fence.planTaskStepSequence || !validTaskPlanOperationStatus(operationStatus) || !validTaskPlanStepStatus(stepStatus) {
			return planStepReadinessEvidenceMissing, nil
		}
		return taskPlanOperationSettlementReason(operationStatus, stepStatus), nil
	case planStepExecutionHub:
		var operationStatus, action, planStepID, agentSessionID, callID, toolName, stepAgentSessionID, stepCallID, stepToolName, stepStatus string
		var planTaskRevision, planRevision, stepTaskRevision, stepSequence int64
		var toolCallDigest, stepRequestDigest []byte
		err := tx.QueryRow(ctx, `SELECT op.status,op.action,op.plan_task_revision,op.plan_revision,op.plan_step_id,
op.agent_session_id,op.call_id,op.tool_name,op.tool_call_digest,step.task_revision,step.agent_session_id,
step.tool_call_key,step.tool_name,step.request_digest,step.sequence,step.status
FROM task_hub_operations op JOIN tasks task ON task.id=op.task_id AND task.owner_id=op.owner_id
JOIN task_steps step ON step.task_id=op.task_id AND step.agent_session_id=op.agent_session_id
 AND step.task_revision=op.plan_task_revision AND step.tool_call_key=op.call_id AND step.tool_name=op.tool_name
WHERE op.owner_id=$1 AND op.task_id=$2 AND op.operation_key=$3`, fence.ownerID, fence.taskID,
			binding.executionID).Scan(&operationStatus, &action, &planTaskRevision, &planRevision, &planStepID,
			&agentSessionID, &callID, &toolName, &toolCallDigest, &stepTaskRevision, &stepAgentSessionID,
			&stepCallID, &stepToolName, &stepRequestDigest, &stepSequence, &stepStatus)
		if errors.Is(err, pgx.ErrNoRows) {
			return planStepReadinessEvidenceMissing, nil
		}
		if err != nil {
			return "", fmt.Errorf("read task plan Hub operation settlement: %w", err)
		}
		if binding.executionID != app.AgentOperationKey(binding.callID) || action != "command" ||
			planTaskRevision != fence.taskRevision || planRevision != fence.planRevision || planStepID != binding.planStepID ||
			agentSessionID != binding.agentSessionID || callID != binding.callID || toolName != binding.toolName ||
			!bytes.Equal(toolCallDigest, binding.requestDigest) ||
			stepAgentSessionID != binding.agentSessionID || stepCallID != binding.callID || stepToolName != binding.toolName ||
			!bytes.Equal(stepRequestDigest, binding.requestDigest) || stepSequence <= fence.planTaskStepSequence ||
			!validTaskPlanOperationStatus(operationStatus) || !validTaskPlanStepStatus(stepStatus) {
			return planStepReadinessEvidenceMissing, nil
		}
		return taskPlanOperationSettlementReason(operationStatus, stepStatus), nil
	case planStepExecutionMCP:
		var operationStatus, callID, toolName, connectorID, agentSessionID, stepCallID, stepToolName, stepStatus string
		var taskRevision, stepTaskRevision, stepSequence int64
		var requestDigest, operationRequestDigest []byte
		err := tx.QueryRow(ctx, `SELECT op.status,COALESCE(op.task_revision,-1),COALESCE(op.call_id,''),op.tool_name,
	COALESCE(op.connector_id,'builtin:' || op.builtin_service),COALESCE(step.agent_session_id,''),COALESCE(step.task_revision,-1),COALESCE(step.tool_call_key,''),
COALESCE(step.tool_name,''),COALESCE(step.request_digest,''::bytea),op.request_hash,step.sequence,step.status
FROM task_mcp_connector_operations op JOIN tasks task ON task.id=op.task_id AND task.owner_id=op.owner_id
JOIN task_steps step ON step.task_id=op.task_id AND step.agent_session_id=$3
 AND step.task_revision=op.task_revision AND step.tool_call_key=op.call_id AND step.tool_name=op.tool_name
WHERE op.id=$1 AND op.task_id=$4 AND op.owner_id=$2`, binding.executionID, fence.ownerID,
			binding.agentSessionID, fence.taskID).Scan(&operationStatus, &taskRevision, &callID, &toolName,
			&connectorID, &agentSessionID, &stepTaskRevision, &stepCallID, &stepToolName, &requestDigest,
			&operationRequestDigest, &stepSequence, &stepStatus)
		if errors.Is(err, pgx.ErrNoRows) {
			return planStepReadinessEvidenceMissing, nil
		}
		if err != nil {
			return "", fmt.Errorf("read task plan MCP settlement: %w", err)
		}
		if taskRevision != fence.taskRevision || stepTaskRevision != fence.taskRevision || callID != binding.callID ||
			toolName != binding.toolName || connectorID != binding.connectorID || agentSessionID != binding.agentSessionID ||
			stepCallID != binding.callID || stepToolName != binding.toolName || !bytes.Equal(requestDigest, binding.requestDigest) ||
			!bytes.Equal(operationRequestDigest, binding.requestDigest) ||
			stepSequence <= fence.planTaskStepSequence || !validTaskPlanOperationStatus(operationStatus) || !validTaskPlanStepStatus(stepStatus) {
			return planStepReadinessEvidenceMissing, nil
		}
		return taskPlanOperationSettlementReason(operationStatus, stepStatus), nil
	case planStepExecutionChild:
		var taskRevision, stepSequence, resultBytes, checkpointThrough int64
		var resultDigestBytes, checkpointDigestBytes int
		var parentSessionID, spawnKey, childStepID, parentStepID, stepStatus string
		var requestDigest []byte
		var cancellationPending, checkpointAvailable bool
		err := tx.QueryRow(ctx, `SELECT child.task_revision,child.parent_session_id,child.spawn_key,child.step_id,
COALESCE(parent.step_id,''),child.request_hash,step.sequence,step.status,child.cancel_requested_at IS NOT NULL,
COALESCE(child.result_bytes,0),COALESCE(octet_length(child.result_sha256),0),child.checkpoint_through_seq,
COALESCE(octet_length(child.checkpoint_digest),0),EXISTS (SELECT 1 FROM task_agent_checkpoints checkpoint
 WHERE checkpoint.task_id=child.task_id AND checkpoint.owner_id=child.owner_id
 AND checkpoint.agent_session_id=child.session_id AND checkpoint.agent_root_session_id=$6
 AND checkpoint.through_seq=child.checkpoint_through_seq AND checkpoint.digest=child.checkpoint_digest)
FROM task_agent_sessions child JOIN tasks task ON task.id=child.task_id AND task.owner_id=child.owner_id
JOIN task_agent_sessions parent ON parent.task_id=child.task_id AND parent.owner_id=child.owner_id
 AND parent.session_id=child.parent_session_id
JOIN task_steps step ON step.task_id=child.task_id AND step.id=child.step_id
WHERE child.task_id=$1 AND child.owner_id=$2 AND child.session_id=$3 AND child.parent_session_id=$4
 AND child.spawn_key=$5`, fence.taskID, fence.ownerID, binding.executionID, binding.agentSessionID,
			binding.callID, fence.agentSessionID).Scan(&taskRevision, &parentSessionID, &spawnKey, &childStepID, &parentStepID,
			&requestDigest, &stepSequence, &stepStatus, &cancellationPending, &resultBytes, &resultDigestBytes,
			&checkpointThrough, &checkpointDigestBytes, &checkpointAvailable)
		if errors.Is(err, pgx.ErrNoRows) {
			return planStepReadinessEvidenceMissing, nil
		}
		if err != nil {
			return "", fmt.Errorf("read task plan child settlement: %w", err)
		}
		if taskRevision != fence.taskRevision || parentSessionID != binding.agentSessionID || spawnKey != binding.callID ||
			childStepID != binding.childStepID || parentStepID != binding.parentStepID ||
			!bytes.Equal(requestDigest, binding.requestDigest) || stepSequence <= fence.planTaskStepSequence ||
			!validTaskPlanStepStatus(stepStatus) {
			return planStepReadinessEvidenceMissing, nil
		}
		if cancellationPending {
			return planStepReadinessCancelled, nil
		}
		if fence.dagContractVersion == 1 && stepStatus == string(task.StepSucceeded) &&
			(resultBytes < 1 || resultBytes > 1<<20 || resultDigestBytes != 32 || checkpointThrough < 0 ||
				checkpointDigestBytes != 32 || !checkpointAvailable) {
			return planStepReadinessEvidenceMissing, nil
		}
		return taskPlanChildSettlementReason(stepStatus), nil
	case planStepExecutionReadTool:
		return taskPlanReadToolSettlementReason(ctx, tx, fence, binding)
	default:
		return planStepReadinessEvidenceMissing, nil
	}
}

func taskPlanReadToolSettlementReason(ctx context.Context, tx pgx.Tx, fence taskPlanStepBindingFence,
	binding taskPlanStepExecutionBinding) (string, error) {
	if binding.kind != planStepExecutionReadTool || binding.connectorID != "" || binding.childStepID != "" ||
		binding.parentStepID != "" || binding.toolName == "" || len(binding.requestDigest) != 32 {
		return planStepReadinessEvidenceMissing, nil
	}
	stepID, status, err := verifyTaskPlanStepReadSource(ctx, tx, fence, binding)
	if err != nil {
		if domain.CodeOf(err) == domain.CodeConflict {
			return planStepReadinessEvidenceMissing, nil
		}
		return "", err
	}
	if status != string(task.StepSucceeded) {
		return taskPlanChildSettlementReason(status), nil
	}
	if len(binding.resultDigest) != 32 || binding.taskStepID == "" || binding.taskStepID != stepID {
		return planStepReadinessPending, nil
	}
	return "", nil
}

func taskPlanOperationSettlementReason(operationStatus, stepStatus string) string {
	if operationStatus == string(task.OperationFailed) || stepStatus == string(task.StepFailed) {
		return planStepReadinessFailed
	}
	if operationStatus == string(task.OperationCancelled) || stepStatus == string(task.StepCancelled) {
		return planStepReadinessCancelled
	}
	if operationStatus == string(task.OperationUnknown) || stepStatus == string(task.StepUnknown) {
		return planStepReadinessUnknown
	}
	if operationStatus == string(task.OperationSucceeded) && stepStatus == string(task.StepSucceeded) {
		return ""
	}
	return planStepReadinessPending
}

func taskPlanChildSettlementReason(stepStatus string) string {
	switch stepStatus {
	case string(task.StepSucceeded):
		return ""
	case string(task.StepFailed):
		return planStepReadinessFailed
	case string(task.StepCancelled):
		return planStepReadinessCancelled
	case string(task.StepUnknown):
		return planStepReadinessUnknown
	default:
		return planStepReadinessPending
	}
}
