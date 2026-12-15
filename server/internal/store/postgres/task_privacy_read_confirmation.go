package postgres

import (
	"context"
	"errors"
	"fmt"
	"sort"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"morde/server/internal/domain"
	"morde/server/internal/domain/project"
)

type taskPrivacyReadTarget struct {
	id             string
	ownerID        string
	projectID      string
	initiatorID    string
	conversationID string
}

// confirmTaskConversationPrivacyReads is the final read fence for Task
// projections. The content snapshot is loaded first; this short transaction
// then shares each conversation row with readers so a concurrent privacy
// revocation either precedes this check and is observed, or follows the
// completed read. Project locks are acquired before conversation locks to
// match membership-revocation lock order.
func (s *Store) confirmTaskConversationPrivacyReads(ctx context.Context, actorID string, taskIDs []string) (map[string]string, error) {
	blocked := make(map[string]string)
	if s == nil || ctx == nil || !domain.ValidUserID(actorID) {
		return nil, domain.InvalidArgument("task_privacy_read", "Task privacy read identity is invalid")
	}
	uniqueIDs := make([]string, 0, len(taskIDs))
	seenIDs := make(map[string]struct{}, len(taskIDs))
	for _, id := range taskIDs {
		if !domain.ValidTaskID(id) {
			return nil, domain.InvalidArgument("task_privacy_read", "Task privacy read identity is invalid")
		}
		if _, exists := seenIDs[id]; exists {
			continue
		}
		seenIDs[id] = struct{}{}
		uniqueIDs = append(uniqueIDs, id)
	}
	if len(uniqueIDs) == 0 {
		return blocked, nil
	}
	sort.Strings(uniqueIDs)
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT id,owner_id,COALESCE(project_id,''),initiator_id,conversation_id
FROM tasks WHERE id=ANY($1::text[]) ORDER BY owner_id,project_id,conversation_id,id`, uniqueIDs)
		if err != nil {
			return fmt.Errorf("load Task privacy read targets: %w", err)
		}
		targets := make([]taskPrivacyReadTarget, 0, len(uniqueIDs))
		for rows.Next() {
			var target taskPrivacyReadTarget
			if err := rows.Scan(&target.id, &target.ownerID, &target.projectID, &target.initiatorID, &target.conversationID); err != nil {
				rows.Close()
				return fmt.Errorf("scan Task privacy read target: %w", err)
			}
			targets = append(targets, target)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return fmt.Errorf("iterate Task privacy read targets: %w", err)
		}
		rows.Close()
		if len(targets) != len(uniqueIDs) {
			return missingTaskError()
		}
		projects := make(map[string]struct{})
		for _, target := range targets {
			ownerID, err := taskOwnerIDForActor(ctx, tx, target.id, actorID, false, false)
			if err != nil {
				return err
			}
			if ownerID != target.ownerID {
				return missingTaskError()
			}
			if target.projectID != "" {
				projects[target.projectID] = struct{}{}
			}
		}
		projectIDs := make([]string, 0, len(projects))
		for id := range projects {
			projectIDs = append(projectIDs, id)
		}
		sort.Strings(projectIDs)
		for _, projectID := range projectIDs {
			if _, _, err := lockProjectForActorInTx(ctx, tx, actorID, projectID, project.RoleViewer, false); err != nil {
				return err
			}
		}
		owners, conversations := make([]string, 0, len(targets)), make([]string, 0, len(targets))
		targetConversationKeys := make(map[string]struct{}, len(targets))
		for _, target := range targets {
			key := target.ownerID + "\x00" + target.conversationID
			if _, exists := targetConversationKeys[key]; exists {
				continue
			}
			targetConversationKeys[key] = struct{}{}
			owners = append(owners, target.ownerID)
			conversations = append(conversations, target.conversationID)
		}
		rows, err = tx.Query(ctx, `SELECT c.owner_id,c.id FROM conversations c
JOIN unnest($1::text[],$2::text[]) requested(owner_id,conversation_id)
  ON requested.owner_id=c.owner_id AND requested.conversation_id=c.id
ORDER BY c.owner_id,c.id FOR SHARE OF c NOWAIT`, owners, conversations)
		if err != nil {
			var postgresErr *pgconn.PgError
			if errors.As(err, &postgresErr) && postgresErr.Code == "55P03" {
				return domain.NewError(domain.CodeConflict, "task conversation is being updated")
			}
			return fmt.Errorf("lock Task privacy read conversations: %w", err)
		}
		locked := make(map[string]struct{}, len(targetConversationKeys))
		for rows.Next() {
			var ownerID, conversationID string
			if err := rows.Scan(&ownerID, &conversationID); err != nil {
				rows.Close()
				return fmt.Errorf("scan locked Task privacy conversation: %w", err)
			}
			locked[ownerID+"\x00"+conversationID] = struct{}{}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return fmt.Errorf("iterate locked Task privacy conversations: %w", err)
		}
		rows.Close()
		if len(locked) != len(targetConversationKeys) {
			return domain.NewError(domain.CodeConflict, "task conversation is unavailable")
		}
		for _, target := range targets {
			reason, err := taskConversationDeliveryBlockedReason(ctx, tx, target.id, target.ownerID)
			if err != nil {
				return fmt.Errorf("confirm Task privacy read: %w", err)
			}
			if reason == "" {
				continue
			}
			_, err = markTaskConversationDeliveryBlockedInTx(ctx, tx, target.id, target.ownerID)
			if err != nil {
				return err
			}
			blocked[target.id] = reason
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return blocked, nil
}
