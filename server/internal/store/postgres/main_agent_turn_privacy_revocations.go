package postgres

import (
	"context"
	"fmt"
	"sort"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/domain/personal"
)

const mainAgentPrivacyAffectedFence = `(f.state='active' OR (f.state='completed' AND (
 EXISTS (SELECT 1 FROM conversation_task_handoffs h JOIN tasks t ON t.id=h.task_id
  WHERE h.message_id=f.message_id AND h.owner_id=f.owner_id AND h.actor_id=f.actor_id
   AND h.conversation_id=f.conversation_id AND h.session_id=f.session_id
   AND t.owner_id=f.owner_id AND t.initiator_id=f.actor_id AND t.conversation_id=f.conversation_id
   AND t.status IN ('queued','running','waiting_user','pausing','paused','cancelling'))
 OR EXISTS (SELECT 1 FROM main_agent_reply_stages s JOIN main_agent_reply_stage_deliveries d ON d.stage_id=s.stage_id
  JOIN tasks t ON t.owner_id=f.owner_id AND t.initiator_id=f.actor_id AND t.conversation_id=f.conversation_id
  JOIN task_events e ON e.task_id=t.id AND e.sequence=1
  WHERE s.message_id=f.message_id AND s.owner_id=f.owner_id AND s.actor_id=f.actor_id
   AND s.conversation_id=f.conversation_id AND t.status IN ('queued','running','waiting_user','pausing','paused','cancelling')
   AND e.payload->'conversation_context'->'message_ids' @> jsonb_build_array(d.message_id))
 OR EXISTS (WITH RECURSIVE ancestry AS (
  SELECT v.service_instance_id,v.owner_id,v.actor_id,v.conversation_id,v.scope_kind,v.scope_id,v.version,v.previous_version
  FROM tasks t JOIN task_events e ON e.task_id=t.id AND e.sequence=1
  JOIN conversation_summary_versions v ON v.service_instance_id=f.service_instance_id AND v.owner_id=f.owner_id
   AND v.actor_id=f.actor_id AND v.conversation_id=f.conversation_id
   AND v.scope_kind=e.payload#>>'{conversation_context,summary,scope_kind}'
   AND v.scope_id=e.payload#>>'{conversation_context,summary,scope_id}'
   AND v.version::text=e.payload#>>'{conversation_context,summary,version}'
  WHERE t.owner_id=f.owner_id AND t.initiator_id=f.actor_id AND t.conversation_id=f.conversation_id
   AND t.status IN ('queued','running','waiting_user','pausing','paused','cancelling')
  UNION ALL
  SELECT v.service_instance_id,v.owner_id,v.actor_id,v.conversation_id,v.scope_kind,v.scope_id,v.version,v.previous_version
  FROM ancestry a JOIN conversation_summary_versions v ON v.service_instance_id=a.service_instance_id
   AND v.owner_id=a.owner_id AND v.actor_id=a.actor_id AND v.conversation_id=a.conversation_id
   AND v.scope_kind=a.scope_kind AND v.scope_id=a.scope_id AND v.version=a.previous_version
 ) SELECT 1 FROM ancestry a JOIN conversation_summary_sources source
  ON source.service_instance_id=a.service_instance_id AND source.owner_id=a.owner_id AND source.actor_id=a.actor_id
   AND source.conversation_id=a.conversation_id AND source.scope_kind=a.scope_kind AND source.scope_id=a.scope_id
   AND source.summary_version=a.version
  WHERE (source.source_kind='memory' AND source.source_object_type='memory' AND
    ($1='memory_setting_changed' OR ($1='preference_changed' AND source.source_id=$3))) OR
   (source.source_kind='message' AND EXISTS (SELECT 1 FROM main_agent_reply_stages s
    JOIN main_agent_reply_stage_deliveries d ON d.stage_id=s.stage_id
    WHERE s.message_id=f.message_id AND d.message_id=source.source_id)))
))) AND (
 ($1='preference_changed' AND f.owner_id=$2 AND f.preferences IS NOT NULL
  AND f.preferences->'items' @> jsonb_build_array(jsonb_build_object('id',$3::text))) OR
 ($1='memory_setting_changed' AND f.owner_id=$2 AND f.preferences IS NOT NULL) OR
 ($1='token_authorization_changed' AND f.actor_id=$2 AND f.authorization_token_id=ANY($4::text[])) OR
 ($1='project_membership_changed' AND f.actor_id=$2 AND f.project_id=$3)
)`

// Session generation invalidation covers the complete encrypted DSH history,
// including completed Turns without active Tasks. It intentionally does not
// apply the Task/reply materialization predicate above.
const mainAgentPrivacySessionGenerationAffectedFence = `(
 ($1='preference_changed' AND f.owner_id=$2 AND f.preferences IS NOT NULL
  AND f.preferences->'items' @> jsonb_build_array(jsonb_build_object('id',$3::text))) OR
 ($1='memory_setting_changed' AND f.owner_id=$2 AND f.preferences IS NOT NULL) OR
 ($1='token_authorization_changed' AND f.actor_id=$2 AND f.authorization_token_id=ANY($4::text[])) OR
 ($1='project_membership_changed' AND f.actor_id=$2 AND f.project_id=$3)
)`

func recordPersonalTurnPrivacyRevocationInTx(ctx context.Context, tx pgx.Tx, ownerID, objectType, objectID string) error {
	kind := ""
	if objectType == personal.ObjectTypeMemory {
		kind = "preference_changed"
	} else if objectType == personal.ObjectTypeSkillSetting && objectID == "builtin_memory" {
		kind = "memory_setting_changed"
	}
	if kind == "" {
		return nil
	}
	return recordMainAgentTurnPrivacyRevocationsInTx(ctx, tx, kind, ownerID, objectID, nil)
}

func recordTokenTurnPrivacyRevocationInTx(ctx context.Context, tx pgx.Tx, ownerID string, tokenIDs []string) error {
	if len(tokenIDs) == 0 {
		return nil
	}
	return recordMainAgentTurnPrivacyRevocationsInTx(ctx, tx, "token_authorization_changed", ownerID, "", tokenIDs)
}

// The supplied statement is a fixed Store-owned UPDATE ... RETURNING id. Its
// row locks, the revocation ledger, and affected Task changes share one tx.
func revokeTokensWithPrivacyRecordInTx(ctx context.Context, tx pgx.Tx, ownerID, query string, args ...any) error {
	rows, err := tx.Query(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("revoke credentials: %w", err)
	}
	var tokenIDs []string
	for rows.Next() {
		var tokenID string
		if err := rows.Scan(&tokenID); err != nil {
			rows.Close()
			return fmt.Errorf("read revoked credential identity: %w", err)
		}
		tokenIDs = append(tokenIDs, tokenID)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return fmt.Errorf("read revoked credentials: %w", err)
	}
	return recordTokenTurnPrivacyRevocationInTx(ctx, tx, ownerID, tokenIDs)
}

func recordProjectTurnPrivacyRevocationInTx(ctx context.Context, tx pgx.Tx, projectID, actorID string) error {
	return recordMainAgentTurnPrivacyRevocationsInTx(ctx, tx, "project_membership_changed", actorID, projectID, nil)
}

// Called by the owning mutation while its token, project member, or account
// counter lock is held. A conflicting dispatch holds conversation SHARE; do
// not wait in reverse order, and do not commit the mutation without its fact.
func recordMainAgentTurnPrivacyRevocationsInTx(ctx context.Context, tx pgx.Tx, kind, actorOrOwner, target string, tokenIDs []string) error {
	if tokenIDs == nil {
		tokenIDs = []string{}
	}
	args := []any{kind, actorOrOwner, target, tokenIDs}
	rows, err := tx.Query(ctx, `SELECT c.id FROM conversations c WHERE EXISTS (
 SELECT 1 FROM main_agent_turn_privacy_fences f JOIN service_identity i
  ON i.singleton=true AND i.instance_id=f.service_instance_id
 WHERE f.conversation_id=c.id AND f.owner_id=c.owner_id AND `+mainAgentPrivacySessionGenerationAffectedFence+`
) OR ($1 IN ('preference_changed','memory_setting_changed') AND c.owner_id=$2 AND EXISTS (
 SELECT 1 FROM conversation_summary_sources source JOIN service_identity i
  ON i.singleton=true AND i.instance_id=source.service_instance_id
 WHERE source.owner_id=c.owner_id AND source.actor_id=c.owner_id AND source.conversation_id=c.id
  AND source.scope_kind='personal' AND source.source_kind='memory' AND source.source_object_type='memory'
  AND ($1='memory_setting_changed' OR source.source_id=$3)
)) OR ($1='project_membership_changed' AND c.project_id=$3 AND EXISTS (
 SELECT 1 FROM conversation_main_agent_session_leases l JOIN service_identity i
  ON i.singleton=true AND i.instance_id=l.service_instance_id
 WHERE l.conversation_id=c.id AND l.owner_id=c.owner_id AND l.actor_id=$2
)) ORDER BY c.id FOR UPDATE NOWAIT`, args...)
	if err != nil {
		return fmt.Errorf("lock conversations before privacy revocation: %w", err)
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return fmt.Errorf("read privacy revocation conversation: %w", err)
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return fmt.Errorf("lock privacy revocation conversations: %w", err)
	}
	if _, err := tx.Exec(ctx, `WITH affected_sessions AS (
 SELECT f.service_instance_id,f.owner_id,f.actor_id,f.conversation_id
 FROM main_agent_turn_privacy_fences f JOIN service_identity i
  ON i.singleton=true AND i.instance_id=f.service_instance_id
 WHERE `+mainAgentPrivacySessionGenerationAffectedFence+`
 UNION
 SELECT source.service_instance_id,source.owner_id,source.actor_id,source.conversation_id
 FROM conversation_summary_sources source JOIN service_identity i
  ON i.singleton=true AND i.instance_id=source.service_instance_id
 WHERE $1 IN ('preference_changed','memory_setting_changed') AND source.owner_id=$2 AND source.actor_id=$2
  AND source.scope_kind='personal' AND source.source_kind='memory' AND source.source_object_type='memory'
  AND ($1='memory_setting_changed' OR source.source_id=$3)
 UNION
 SELECT l.service_instance_id,l.owner_id,l.actor_id,l.conversation_id
 FROM conversation_main_agent_session_leases l JOIN service_identity i
  ON i.singleton=true AND i.instance_id=l.service_instance_id
 JOIN conversations c ON c.id=l.conversation_id AND c.owner_id=l.owner_id
 WHERE $1='project_membership_changed' AND c.project_id=$3 AND l.actor_id=$2
)
UPDATE conversation_main_agent_session_leases l
SET session_generation=l.session_generation+1,updated_at=clock_timestamp()
FROM affected_sessions a
WHERE l.service_instance_id=a.service_instance_id AND l.owner_id=a.owner_id AND l.actor_id=a.actor_id
 AND l.conversation_id=a.conversation_id`, args...); err != nil {
		return fmt.Errorf("advance main Agent privacy session generation: %w", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO main_agent_turn_privacy_revocations
(message_id,service_instance_id,owner_id,actor_id,conversation_id,session_id,authorization_version,authorization_digest,kind)
SELECT f.message_id,f.service_instance_id,f.owner_id,f.actor_id,f.conversation_id,f.session_id,
 f.authorization_version,f.authorization_digest,$1
FROM main_agent_turn_privacy_fences f JOIN service_identity i ON i.singleton=true AND i.instance_id=f.service_instance_id
WHERE `+mainAgentPrivacyAffectedFence+` ON CONFLICT DO NOTHING`, args...); err != nil {
		return fmt.Errorf("record main Agent privacy revocation: %w", err)
	}
	rows, err = tx.Query(ctx, `SELECT f.message_id FROM main_agent_turn_privacy_fences f
JOIN service_identity i ON i.singleton=true AND i.instance_id=f.service_instance_id
WHERE `+mainAgentPrivacyAffectedFence+` ORDER BY f.message_id`, args...)
	if err != nil {
		return fmt.Errorf("read revoked main Agent turns: %w", err)
	}
	var messageIDs []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		messageIDs = append(messageIDs, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	if err := materializeInheritedTaskPrivacyBlocksInTx(ctx, tx, messageIDs, kind, target); err != nil {
		return err
	}
	return materializeDirectSummaryMemoryBlocksInTx(ctx, tx, kind, actorOrOwner, target)
}

// A Task can pin a summary that contains a memory even when no main Turn
// fence recorded that memory. Follow the persisted source and version chain
// directly; a shared conversation alone is never evidence of inheritance.
func materializeDirectSummaryMemoryBlocksInTx(ctx context.Context, tx pgx.Tx, kind, ownerID, memoryID string) error {
	if kind != "preference_changed" && kind != "memory_setting_changed" {
		return nil
	}
	rows, err := tx.Query(ctx, `WITH RECURSIVE affected AS (
 SELECT v.service_instance_id,v.owner_id,v.actor_id,v.conversation_id,v.scope_kind,v.scope_id,v.version
 FROM conversation_summary_sources source JOIN service_identity i
  ON i.singleton=true AND i.instance_id=source.service_instance_id
 JOIN conversation_summary_versions v ON v.service_instance_id=source.service_instance_id
  AND v.owner_id=source.owner_id AND v.actor_id=source.actor_id AND v.conversation_id=source.conversation_id
  AND v.scope_kind=source.scope_kind AND v.scope_id=source.scope_id AND v.version=source.summary_version
 WHERE source.owner_id=$1 AND source.actor_id=$1 AND source.scope_kind='personal'
  AND source.source_kind='memory' AND source.source_object_type='memory'
  AND ($2='memory_setting_changed' OR source.source_id=$3)
 UNION
 SELECT v.service_instance_id,v.owner_id,v.actor_id,v.conversation_id,v.scope_kind,v.scope_id,v.version
 FROM affected a JOIN conversation_summary_versions v ON v.service_instance_id=a.service_instance_id
  AND v.owner_id=a.owner_id AND v.actor_id=a.actor_id AND v.conversation_id=a.conversation_id
  AND v.scope_kind=a.scope_kind AND v.scope_id=a.scope_id AND v.previous_version=a.version
)
SELECT t.id FROM tasks t
WHERE t.owner_id=$1 AND t.initiator_id=$1 AND t.project_id IS NULL
 AND t.status IN ('queued','running','waiting_user','pausing','paused','cancelling')
 AND t.conversation_delivery_blocked_reason IS NULL AND EXISTS (
  SELECT 1 FROM task_events e JOIN affected a ON a.owner_id=t.owner_id AND a.actor_id=t.initiator_id
   AND a.conversation_id=t.conversation_id
   AND a.scope_kind=e.payload#>>'{conversation_context,summary,scope_kind}'
   AND a.scope_id=e.payload#>>'{conversation_context,summary,scope_id}'
   AND a.version::text=e.payload#>>'{conversation_context,summary,version}'
  WHERE e.task_id=t.id AND e.sequence=1
 ) ORDER BY t.id FOR UPDATE OF t NOWAIT`, ownerID, kind, memoryID)
	if err != nil {
		return fmt.Errorf("lock Tasks inheriting revoked summary memory: %w", err)
	}
	var taskIDs []string
	for rows.Next() {
		var taskID string
		if err := rows.Scan(&taskID); err != nil {
			rows.Close()
			return err
		}
		taskIDs = append(taskIDs, taskID)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, taskID := range taskIDs {
		if _, err := markTaskConversationDeliveryBlockedInTx(ctx, tx, taskID, ownerID); err != nil {
			return err
		}
	}
	return nil
}

// Match only an explicit same-Turn handoff, a fixed message reference, or a
// fixed summary's recorded sources. Never infer inheritance from a shared
// conversation or a Task's creation time alone.
func materializeInheritedTaskPrivacyBlocksInTx(ctx context.Context, tx pgx.Tx, messageIDs []string, kind, target string) error {
	if len(messageIDs) == 0 {
		return nil
	}
	rows, err := tx.Query(ctx, `WITH RECURSIVE summary_ancestry AS (
 SELECT t.id AS task_id,f.message_id AS turn_message_id,v.service_instance_id,v.owner_id,v.actor_id,v.conversation_id,
  v.scope_kind,v.scope_id,v.version,v.previous_version
 FROM tasks t JOIN task_events e ON e.task_id=t.id AND e.sequence=1
 JOIN main_agent_turn_privacy_fences f ON f.message_id=ANY($1::text[]) AND f.owner_id=t.owner_id
  AND f.actor_id=t.initiator_id AND f.conversation_id=t.conversation_id
 JOIN conversation_summary_versions v ON v.service_instance_id=f.service_instance_id AND v.owner_id=f.owner_id
  AND v.actor_id=f.actor_id AND v.conversation_id=f.conversation_id
  AND v.scope_kind=e.payload#>>'{conversation_context,summary,scope_kind}'
  AND v.scope_id=e.payload#>>'{conversation_context,summary,scope_id}'
  AND v.version::text=e.payload#>>'{conversation_context,summary,version}'
 WHERE t.status IN ('queued','running','waiting_user','pausing','paused','cancelling')
 UNION ALL
 SELECT a.task_id,a.turn_message_id,v.service_instance_id,v.owner_id,v.actor_id,v.conversation_id,
  v.scope_kind,v.scope_id,v.version,v.previous_version
 FROM summary_ancestry a JOIN conversation_summary_versions v ON v.service_instance_id=a.service_instance_id
  AND v.owner_id=a.owner_id AND v.actor_id=a.actor_id AND v.conversation_id=a.conversation_id
  AND v.scope_kind=a.scope_kind AND v.scope_id=a.scope_id AND v.version=a.previous_version
)
SELECT t.id,t.owner_id FROM tasks t
WHERE t.status IN ('queued','running','waiting_user','pausing','paused','cancelling')
 AND t.conversation_delivery_blocked_reason IS NULL AND (
  EXISTS (SELECT 1 FROM conversation_task_handoffs h JOIN main_agent_turn_privacy_fences f
   ON f.message_id=h.message_id AND f.owner_id=h.owner_id AND f.actor_id=h.actor_id
    AND f.conversation_id=h.conversation_id AND f.session_id=h.session_id
   WHERE f.message_id=ANY($1::text[]) AND h.task_id=t.id AND t.owner_id=f.owner_id
    AND t.initiator_id=f.actor_id AND t.conversation_id=f.conversation_id)
  OR EXISTS (SELECT 1 FROM task_events e JOIN main_agent_reply_stages s
   ON s.message_id=ANY($1::text[]) AND s.owner_id=t.owner_id AND s.actor_id=t.initiator_id
    AND s.conversation_id=t.conversation_id
   JOIN main_agent_reply_stage_deliveries d ON d.stage_id=s.stage_id
   WHERE e.task_id=t.id AND e.sequence=1
    AND e.payload->'conversation_context'->'message_ids' @> jsonb_build_array(d.message_id))
  OR EXISTS (SELECT 1 FROM summary_ancestry a JOIN conversation_summary_sources source
   ON source.service_instance_id=a.service_instance_id AND source.owner_id=a.owner_id AND source.actor_id=a.actor_id
    AND source.conversation_id=a.conversation_id AND source.scope_kind=a.scope_kind AND source.scope_id=a.scope_id
    AND source.summary_version=a.version
   WHERE a.task_id=t.id AND (
    (source.source_kind='memory' AND source.source_object_type='memory' AND
      ($2='memory_setting_changed' OR ($2='preference_changed' AND source.source_id=$3))) OR
    (source.source_kind='message' AND EXISTS (SELECT 1 FROM main_agent_reply_stages s
      JOIN main_agent_reply_stage_deliveries d ON d.stage_id=s.stage_id
      WHERE s.message_id=a.turn_message_id AND d.message_id=source.source_id))
   ))
 ) ORDER BY t.owner_id,t.id FOR UPDATE OF t NOWAIT`, messageIDs, kind, target)
	if err != nil {
		return fmt.Errorf("lock Tasks inheriting revoked context: %w", err)
	}
	byOwner := make(map[string][]string)
	for rows.Next() {
		var taskID, ownerID string
		if err := rows.Scan(&taskID, &ownerID); err != nil {
			rows.Close()
			return err
		}
		byOwner[ownerID] = append(byOwner[ownerID], taskID)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	owners := make([]string, 0, len(byOwner))
	for owner := range byOwner {
		owners = append(owners, owner)
	}
	sort.Strings(owners)
	for _, owner := range owners {
		for _, taskID := range byOwner[owner] {
			if _, err := markTaskConversationDeliveryBlockedInTx(ctx, tx, taskID, owner); err != nil {
				return err
			}
		}
	}
	return nil
}
