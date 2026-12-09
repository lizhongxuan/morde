package postgres

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
)

// Callers convert this outcome into a clarification in the original Turn.
var errMainConversationTaskTargetAmbiguous = errors.New("main conversation Task target is ambiguous")

var mainConversationTaskIDMention = regexp.MustCompile(`\bq[a-z0-9]{7}\b`)

// prepareMainConversationEvidenceTargetInTx must run before acquiring route or
// Task locks. Host member revocation locks the Host before touching Tasks.
// The caller passes the resulting Host identity to the evidence resolver,
// which checks that the Task still targets the same Host under its row lock.
func prepareMainConversationEvidenceTargetInTx(ctx context.Context, tx pgx.Tx,
	claim app.ConversationRouteClaim, taskID string) (string, error) {
	if !domain.ValidTaskID(taskID) {
		return "", domain.InvalidArgument("route_decision", "Task evidence target is invalid")
	}
	if _, err := taskOwnerIDForActor(ctx, tx, taskID, claim.Message.ActorID, false, false); err != nil {
		return "", err
	}
	var hostID string
	err := tx.QueryRow(ctx, `SELECT COALESCE(host_id,'') FROM tasks
WHERE id=$1 AND owner_id=$2 AND initiator_id=$3 AND conversation_id=$4
 AND project_id IS NOT DISTINCT FROM NULLIF($5,'')`, taskID, claim.Message.OwnerID,
		claim.Message.ActorID, claim.Message.ConversationID, claim.Input.ProjectID).Scan(&hostID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", domain.NewError(domain.CodeNotFound, "task not found")
	}
	if err != nil {
		return "", fmt.Errorf("read Task evidence Host: %w", err)
	}
	if hostID != "" {
		if err := lockTaskTargetHost(ctx, tx, hostID, claim.Message.ActorID); err != nil {
			return "", err
		}
		// In addition to the Host lock, hold the actual grant row: callers that
		// revoke a grant directly must also wait until this decision commits.
		var ownerID string
		if err := tx.QueryRow(ctx, `SELECT owner_id FROM hosts WHERE id=$1`, hostID).Scan(&ownerID); err != nil {
			return "", domain.NewError(domain.CodeNotFound, "task host is unavailable")
		}
		if ownerID != claim.Message.ActorID {
			var locked string
			err := tx.QueryRow(ctx, `SELECT user_id FROM host_members WHERE host_id=$1 AND owner_id=$2 AND user_id=$3
 AND revoked_at IS NULL AND 'desktop:control'=ANY(permissions) FOR SHARE`, hostID, ownerID, claim.Message.ActorID).Scan(&locked)
			if errors.Is(err, pgx.ErrNoRows) {
				return "", domain.NewError(domain.CodeNotFound, "task host is unavailable")
			}
			if err != nil {
				return "", fmt.Errorf("lock Task Host grant: %w", err)
			}
		}
	}
	return hostID, nil
}

// resolveMainConversationTaskEvidenceInTx authenticates a result actually
// observed by this Turn, then rechecks the target and its authorization under
// the route transaction. Before calling it, the caller must lock the route
// and main-session lease, then lock the full live Task set in ID order. It
// does not mutate the selected Task.
func (s *Store) resolveMainConversationTaskEvidenceInTx(ctx context.Context, tx pgx.Tx,
	claim app.ConversationRouteClaim, current app.ConversationRouteContext,
	decision app.ConversationRouteDecision, expectedHostID string) (app.ConversationRouteCandidate, error) {
	if claim.ExecutionVersion != app.ConversationRouteExecutionVersionMainAgent ||
		!app.ValidDSHModelToolCallID(decision.ToolEvidenceCallID) || !domain.ValidTaskID(decision.TaskID) ||
		decision.ExpectedRevision < 0 {
		return app.ConversationRouteCandidate{}, domain.InvalidArgument("route_decision", "Task evidence identity is invalid")
	}
	parsed := app.ParseMainConversationRouteDecisionForContext(decision.ModelOutput, current)
	if parsed.InvalidOutput || parsed.Action != decision.Action || parsed.TaskID != decision.TaskID ||
		parsed.ExpectedRevision != decision.ExpectedRevision || parsed.ToolEvidenceCallID != decision.ToolEvidenceCallID ||
		parsed.Acknowledge != decision.Acknowledge || parsed.FileDeliveryIntent != decision.FileDeliveryIntent {
		return app.ConversationRouteCandidate{}, domain.NewError(domain.CodeConflict, "Task decision evidence changed")
	}
	switch decision.Action {
	case app.ConversationRouteStatus, app.ConversationRouteUpdate, app.ConversationRouteStop, app.ConversationRouteResume:
	default:
		return app.ConversationRouteCandidate{}, domain.InvalidArgument("route_decision", "Task evidence action is invalid")
	}
	if !app.ValidMainConversationEvidenceActionIntent(current.Content, decision.Action) {
		return app.ConversationRouteCandidate{}, errMainConversationTaskTargetAmbiguous
	}
	result, err := s.mainConversationToolResultInTx(ctx, tx, claim, decision.ToolEvidenceCallID, app.CloudDSHMainConversationTasksToolName)
	if err != nil {
		return app.ConversationRouteCandidate{}, err
	}
	observed, ok := app.MainConversationTaskToolResultTarget(result, decision.TaskID, decision.ExpectedRevision, decision.ToolEvidenceCallID)
	if !ok {
		return app.ConversationRouteCandidate{}, domain.NewError(domain.CodeConflict, "Task was not present in the observed tool result")
	}
	if err := requireConversationRouteScope(ctx, tx, claim, identity.ScopeTaskRead); err != nil {
		return app.ConversationRouteCandidate{}, err
	}
	if decision.Action != app.ConversationRouteStatus {
		if err := requireConversationRouteScope(ctx, tx, claim, identity.ScopeTaskControl); err != nil {
			return app.ConversationRouteCandidate{}, err
		}
	}
	if _, err := taskOwnerIDForActor(ctx, tx, decision.TaskID, claim.Message.ActorID, decision.Action != app.ConversationRouteStatus, false); err != nil {
		return app.ConversationRouteCandidate{}, err
	}
	var candidate app.ConversationRouteCandidate
	var status, hostID string
	err = tx.QueryRow(ctx, `SELECT t.id,t.initiator_id,t.objective,t.status,t.desired_revision,COALESCE(t.host_id,'')
FROM tasks t WHERE t.id=$1 AND t.owner_id=$2 AND t.initiator_id=$3 AND t.conversation_id=$4
 AND t.project_id IS NOT DISTINCT FROM NULLIF($5,'')
 AND NOT EXISTS (SELECT 1 FROM conversation_route_internal_tool_calls internal_tool WHERE internal_tool.task_id=t.id)
FOR UPDATE OF t`, decision.TaskID, claim.Message.OwnerID, claim.Message.ActorID, claim.Message.ConversationID,
		claim.Input.ProjectID).Scan(&candidate.TaskID, &candidate.InitiatorID, &candidate.Objective, &status, &candidate.Revision, &hostID)
	if errors.Is(err, pgx.ErrNoRows) {
		return app.ConversationRouteCandidate{}, domain.NewError(domain.CodeNotFound, "task not found")
	}
	if err != nil {
		return app.ConversationRouteCandidate{}, fmt.Errorf("read tool-evidenced Task: %w", err)
	}
	candidate.Status = task.Status(status)
	if candidate.Revision != observed.Revision || candidate.Status != observed.Status || hostID != expectedHostID ||
		decision.Action == app.ConversationRouteResume && candidate.Status != task.StatusPaused {
		return app.ConversationRouteCandidate{}, domain.NewError(domain.CodeConflict, "task changed; read it again")
	}
	explicit, err := mainConversationEvidenceTargetExplicitInTx(ctx, tx, claim, current, candidate, observed.ObjectiveTruncated)
	if err != nil {
		return app.ConversationRouteCandidate{}, err
	}
	if !explicit {
		return app.ConversationRouteCandidate{}, errMainConversationTaskTargetAmbiguous
	}
	return candidate, nil
}

// A partial page may identify a selected Task but cannot prove it is the only
// possible target. Require a selected reference, a unique mentioned ID, or an
// untruncated objective uniquely mentioned among a fully inspected live set.
func mainConversationEvidenceTargetExplicitInTx(ctx context.Context, tx pgx.Tx, claim app.ConversationRouteClaim,
	current app.ConversationRouteContext, candidate app.ConversationRouteCandidate, observedObjectiveTruncated bool) (bool, error) {
	if claim.Input.ReferenceTaskID != "" {
		return claim.Input.ReferenceTaskID == candidate.TaskID, nil
	}
	content := strings.ToLower(current.Content)
	mentions := mainConversationTaskIDMention.FindAllString(content, -1)
	targetMentioned := false
	for _, mention := range mentions {
		if mention == candidate.TaskID {
			targetMentioned = true
		} else {
			return false, nil
		}
	}
	if targetMentioned {
		return true, nil
	}
	objective := strings.TrimSpace(candidate.Objective)
	if observedObjectiveTruncated || utf8.RuneCountInString(objective) < 2 || !strings.Contains(content, strings.ToLower(objective)) {
		return false, nil
	}
	_, _, incomplete, err := loadLiveConversationTaskCandidatesInTx(ctx, tx, claim, true)
	if err != nil {
		return false, err
	}
	if incomplete {
		return false, nil
	}
	var otherMentioned bool
	err = tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM tasks t
WHERE t.owner_id=$1 AND t.initiator_id=$2 AND t.conversation_id=$3
 AND t.project_id IS NOT DISTINCT FROM NULLIF($4,'') AND t.id<>$5
 AND t.status IN ('queued','running','waiting_user','pausing','paused','cancelling')
 AND NOT EXISTS (SELECT 1 FROM conversation_route_internal_tool_calls internal_tool WHERE internal_tool.task_id=t.id)
 AND length(btrim(t.objective))>=2 AND strpos(lower($6),lower(btrim(t.objective)))>0)`,
		claim.Message.OwnerID, claim.Message.ActorID, claim.Message.ConversationID, claim.Input.ProjectID, candidate.TaskID, current.Content).Scan(&otherMentioned)
	if err != nil {
		return false, fmt.Errorf("check explicit Task target: %w", err)
	}
	return !otherMentioned, nil
}
