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
	"morde/server/internal/domain/project"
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
	if claim.Input.ProjectID != "" {
		if _, _, err := lockProjectForActorInTx(ctx, tx, claim.Message.ActorID, claim.Input.ProjectID, project.RoleMember, false); err != nil {
			return "", err
		}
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
	case app.ConversationRouteStatus, app.ConversationRouteUpdate, app.ConversationRouteStop,
		app.ConversationRoutePause, app.ConversationRouteResume:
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
		decision.Action == app.ConversationRouteResume && candidate.Status != task.StatusPaused ||
		decision.Action == app.ConversationRoutePause && candidate.Status != task.StatusQueued && candidate.Status != task.StatusRunning {
		return app.ConversationRouteCandidate{}, domain.NewError(domain.CodeConflict, "task changed; read it again")
	}
	explicit, err := s.mainConversationEvidenceTargetExplicitInTx(ctx, tx, claim, current, candidate, observed.ObjectiveTruncated,
		decision.ToolEvidenceCallID, result)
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
// untruncated objective uniquely mentioned among a live set whose complete
// candidate pages were observed in this Turn.
func (s *Store) mainConversationEvidenceTargetExplicitInTx(ctx context.Context, tx pgx.Tx, claim app.ConversationRouteClaim,
	current app.ConversationRouteContext, candidate app.ConversationRouteCandidate, observedObjectiveTruncated bool,
	observedCallID string, observedResult app.AgentToolResult) (bool, error) {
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
	_, liveDigest, incomplete, err := loadLiveConversationTaskCandidatesInTx(ctx, tx, claim, true)
	if err != nil {
		return false, err
	}
	if incomplete {
		completeScan, err := s.hasCompleteMainConversationTaskCandidateScanInTx(ctx, tx, claim, liveDigest, observedCallID, observedResult)
		if err != nil {
			return false, err
		}
		if !completeScan {
			return false, nil
		}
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

// hasCompleteMainConversationTaskCandidateScanInTx checks that this Turn
// observed the final complete page of a paginated morde_conversation_tasks
// candidate scan matching the current live Task set digest.
func (s *Store) hasCompleteMainConversationTaskCandidateScanInTx(ctx context.Context, tx pgx.Tx,
	claim app.ConversationRouteClaim, liveDigest []byte, observedCallID string, observedResult app.AgentToolResult) (bool, error) {
	if len(liveDigest) != 32 {
		return false, nil
	}
	turnIdentity := app.ConversationMainAgentIdentityForClaim(claim)
	var snapshotID string
	err := tx.QueryRow(ctx, `SELECT snapshot_id FROM conversation_task_candidate_snapshots
WHERE service_instance_id=$1::uuid AND message_id=$2 AND owner_id=$3
 AND actor_id=$4 AND conversation_id=$5 AND session_id=$6 AND authorization_version=$7
 AND candidate_digest=$8`, claim.ServiceInstanceID, claim.Message.ID, claim.Message.OwnerID,
		claim.Message.ActorID, claim.Message.ConversationID, turnIdentity.SessionID, claim.Authorization.Version, liveDigest).Scan(&snapshotID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read complete Task candidate snapshot: %w", err)
	}
	if app.MainConversationTaskToolResultSnapshot(observedResult, snapshotID, observedCallID) {
		return true, nil
	}
	rows, err := tx.Query(ctx, `SELECT t.call_id
FROM conversation_main_agent_tool_calls t
JOIN conversation_main_agent_tool_checkpoint_results r
  ON r.message_id=t.message_id AND r.session_id=t.session_id AND r.call_id=t.call_id
JOIN conversation_main_agent_checkpoint_pages p
  ON p.service_instance_id=t.service_instance_id AND p.owner_id=t.owner_id AND p.actor_id=t.actor_id
 AND p.conversation_id=t.conversation_id AND p.session_id=t.session_id AND p.digest=r.checkpoint_digest
 AND r.result_event_sequence BETWEEN p.from_sequence AND p.through_sequence
WHERE t.service_instance_id=$1::uuid AND t.owner_id=$2 AND t.actor_id=$3 AND t.conversation_id=$4
  AND t.message_id=$5 AND t.session_id=$6 AND t.tool_name=$7
  AND t.authorization_version=$8 AND t.state='settled'
  AND t.rendered_result_digest=r.rendered_result_digest
  AND r.result_event_sequence>t.checkpoint_through_sequence
  AND t.call_id<>$9
GROUP BY t.call_id
ORDER BY max(r.result_event_sequence) DESC LIMIT 256`, turnIdentity.ServiceInstanceID, turnIdentity.OwnerID,
		turnIdentity.ActorID, turnIdentity.ConversationID, claim.Message.ID, turnIdentity.SessionID,
		app.CloudDSHMainConversationTasksToolName, claim.Authorization.Version, observedCallID)
	if err != nil {
		return false, fmt.Errorf("list checkpointed Task candidate pages: %w", err)
	}
	var callIDs []string
	for rows.Next() {
		var callID string
		if err := rows.Scan(&callID); err != nil {
			rows.Close()
			return false, fmt.Errorf("scan checkpointed Task candidate page call: %w", err)
		}
		callIDs = append(callIDs, callID)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return false, fmt.Errorf("iterate checkpointed Task candidate pages: %w", err)
	}
	rows.Close()
	for _, callID := range callIDs {
		result, err := s.mainConversationToolResultInTx(ctx, tx, claim, callID, app.CloudDSHMainConversationTasksToolName)
		if err != nil {
			if domain.CodeOf(err) == domain.CodeConflict {
				continue
			}
			return false, err
		}
		if app.MainConversationTaskToolResultSnapshot(result, snapshotID, callID) {
			return true, nil
		}
	}
	return false, nil
}
