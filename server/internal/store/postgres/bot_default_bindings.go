package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
)

// ensureConversationDefaultBotInTx records the default identity without
// changing an existing conversation's binding. The conversation and the
// profile revision are bound in the caller's transaction.
func ensureConversationDefaultBotInTx(ctx context.Context, tx pgx.Tx, conversationID, ownerID string) error {
	if !domain.ValidConversationID(conversationID) || !domain.ValidUserID(ownerID) {
		return domain.InvalidArgument("bot_binding", "conversation Bot scope is invalid")
	}
	var scope string
	err := tx.QueryRow(ctx, `SELECT bot_scope_key FROM conversations WHERE id=$1 AND owner_id=$2 FOR UPDATE`,
		conversationID, ownerID).Scan(&scope)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.NewError(domain.CodeNotFound, "conversation not found")
	}
	if err != nil {
		return fmt.Errorf("lock conversation for Bot binding: %w", err)
	}
	var existing bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM conversation_bot_bindings
WHERE conversation_id=$1 AND owner_id=$2 AND scope_key=$3)`, conversationID, ownerID, scope).Scan(&existing); err != nil {
		return fmt.Errorf("read conversation Bot binding: %w", err)
	}
	if existing {
		return nil
	}
	if _, err := tx.Exec(ctx, `INSERT INTO bot_profiles(id,owner_id,project_id,is_default)
VALUES ('bot_'||replace(gen_random_uuid()::text,'-',''),$1,NULLIF($2,''),true)
ON CONFLICT (owner_id,scope_key) WHERE is_default DO NOTHING`, ownerID, scope); err != nil {
		return fmt.Errorf("create default Bot identity: %w", err)
	}
	var botID string
	if err := tx.QueryRow(ctx, `SELECT id FROM bot_profiles WHERE owner_id=$1 AND scope_key=$2 AND is_default FOR SHARE`,
		ownerID, scope).Scan(&botID); err != nil {
		return fmt.Errorf("read default Bot identity: %w", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO bot_profile_versions(bot_id,version,display_name,created_by)
VALUES ($1,1,'默认助手',$2) ON CONFLICT (bot_id,version) DO NOTHING`, botID, ownerID); err != nil {
		return fmt.Errorf("create default Bot configuration: %w", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO conversation_bot_bindings(conversation_id,owner_id,scope_key,bot_id)
VALUES ($1,$2,$3,$4) ON CONFLICT (conversation_id) DO NOTHING`, conversationID, ownerID, scope, botID); err != nil {
		return fmt.Errorf("bind default Bot to conversation: %w", err)
	}
	return nil
}

// bindTaskBotInTx snapshots the selected Bot profile version at Task creation.
// The legacy execution contract remains unchanged until the Bot executor has
// separately passed the authorization and checkpoint-compatibility gates.
func bindTaskBotInTx(ctx context.Context, tx pgx.Tx, value task.Task) error {
	if err := ensureConversationDefaultBotInTx(ctx, tx, value.ConversationID, value.OwnerID); err != nil {
		return err
	}
	var botID, state string
	var version int64
	err := tx.QueryRow(ctx, `SELECT b.id,b.current_version,b.state FROM conversation_bot_bindings binding
JOIN bot_profiles b ON b.id=binding.bot_id AND b.owner_id=binding.owner_id AND b.scope_key=binding.scope_key
WHERE binding.conversation_id=$1 AND binding.owner_id=$2 FOR SHARE OF b`, value.ConversationID, value.OwnerID).
		Scan(&botID, &version, &state)
	if err != nil {
		return fmt.Errorf("read Task Bot identity: %w", err)
	}
	if state != "active" {
		return domain.NewError(domain.CodeConflict, "Bot is disabled and cannot accept a new Task")
	}
	if _, err := tx.Exec(ctx, `INSERT INTO task_bot_bindings(task_id,owner_id,conversation_id,bot_id,profile_version)
VALUES ($1,$2,$3,$4,$5)`, value.ID, value.OwnerID, value.ConversationID, botID, version); err != nil {
		return fmt.Errorf("bind Task to Bot configuration: %w", err)
	}
	return nil
}

// A fork owned by the same account retains its source Bot. A project member's
// separately owned fork receives that member's own default instead of gaining
// the source owner's private Bot identity or memory.
func bindForkConversationBotInTx(ctx context.Context, tx pgx.Tx, sourceID, sourceOwnerID, branchID, branchOwnerID string) error {
	if sourceOwnerID != branchOwnerID {
		return ensureConversationDefaultBotInTx(ctx, tx, branchID, branchOwnerID)
	}
	if err := ensureConversationDefaultBotInTx(ctx, tx, sourceID, sourceOwnerID); err != nil {
		return err
	}
	result, err := tx.Exec(ctx, `INSERT INTO conversation_bot_bindings(conversation_id,owner_id,scope_key,bot_id)
SELECT branch.id,branch.owner_id,branch.bot_scope_key,source.bot_id FROM conversations branch
JOIN conversation_bot_bindings source ON source.conversation_id=$1 AND source.owner_id=$2
WHERE branch.id=$3 AND branch.owner_id=$4 AND branch.bot_scope_key=source.scope_key`,
		sourceID, sourceOwnerID, branchID, branchOwnerID)
	if err != nil {
		return fmt.Errorf("bind fork to source Bot: %w", err)
	}
	if result.RowsAffected() != 1 {
		return domain.NewError(domain.CodeConflict, "conversation fork Bot scope changed")
	}
	return nil
}
