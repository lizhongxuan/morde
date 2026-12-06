package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"
	"morde/server/internal/domain/personal"
)

// lockConversationRoutePersonalPreferences fences every explicitly used
// preference through the route transaction. Personal mutations serialize on
// account_change_counters, so an update either commits before this check and is
// rejected here, or waits until the route result commits.
func lockConversationRoutePersonalPreferences(ctx context.Context, tx pgx.Tx, claim app.ConversationRouteClaim,
	snapshot app.ConversationRouteSnapshot) error {
	value := snapshot.Context.PersonalPreferences
	if value == nil || len(value.Items) == 0 {
		return nil
	}
	if claim.Input.ProjectID != "" || claim.Message.Role != conversation.RoleUser || claim.Message.ActorID != claim.Message.OwnerID ||
		value.OwnerID != claim.Message.OwnerID || value.ConversationID != claim.Message.ConversationID ||
		value.TokenID != claim.Authorization.TokenID || string(value.CredentialKind) != claim.Authorization.Kind ||
		value.AuthorizationVersion != claim.Authorization.Version || !value.MemoryEnabled ||
		value.SettingsRevision < 0 || value.DataWatermark < 0 || len(value.Items) > 8 {
		return domain.NewError(domain.CodeForbidden, "conversation personal preference fence identity is invalid")
	}
	if !domain.ValidUserID(value.OwnerID) || !domain.ValidConversationID(value.ConversationID) ||
		!domain.ValidTokenID(value.TokenID) || !domain.ValidServiceInstanceID(claim.ServiceInstanceID) {
		return domain.InvalidArgument("route_personal_preferences", "conversation personal preference identity is invalid")
	}

	if _, err := tx.Exec(ctx, `INSERT INTO account_change_counters (service_instance_id, owner_id, last_sequence)
VALUES ($1::uuid,$2,0) ON CONFLICT (service_instance_id, owner_id) DO NOTHING`, claim.ServiceInstanceID, value.OwnerID); err != nil {
		return fmt.Errorf("ensure personal preference change fence: %w", err)
	}
	var lastSequence int64
	if err := tx.QueryRow(ctx, `SELECT last_sequence FROM account_change_counters
WHERE service_instance_id=$1::uuid AND owner_id=$2 FOR SHARE`, claim.ServiceInstanceID, value.OwnerID).Scan(&lastSequence); err != nil {
		return fmt.Errorf("lock personal preference change fence: %w", err)
	}
	if lastSequence < 0 {
		return domain.NewError(domain.CodeInternal, "personal preference change fence is invalid")
	}

	enabled, settingRevision, err := conversationRouteMemorySettingInTx(ctx, tx, claim.ServiceInstanceID, value.OwnerID)
	if err != nil {
		return err
	}
	if !enabled || settingRevision != value.SettingsRevision {
		return domain.NewError(domain.CodeConflict, "conversation personal memory setting changed before route delivery")
	}
	seen := make(map[string]struct{}, len(value.Items))
	for _, item := range value.Items {
		if personal.ValidateObjectIdentifier(personal.ObjectTypeMemory, item.ObjectID) != nil || item.Revision < 1 || item.Content == "" {
			return domain.InvalidArgument("route_personal_preferences", "conversation personal preference version is invalid")
		}
		if _, exists := seen[item.ObjectID]; exists {
			return domain.InvalidArgument("route_personal_preferences", "conversation personal preference is repeated")
		}
		seen[item.ObjectID] = struct{}{}
		var revision int64
		var deleted bool
		err := tx.QueryRow(ctx, `SELECT revision,is_deleted FROM account_object_versions
WHERE service_instance_id=$1::uuid AND owner_id=$2 AND object_type=$3 AND object_id=$4 FOR SHARE`,
			claim.ServiceInstanceID, value.OwnerID, personal.ObjectTypeMemory, item.ObjectID).Scan(&revision, &deleted)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && (deleted || revision != item.Revision)) {
			return domain.NewError(domain.CodeConflict, "conversation personal preference changed before route delivery")
		}
		if err != nil {
			return fmt.Errorf("verify conversation personal preference version: %w", err)
		}
	}
	return nil
}

func conversationRouteMemorySettingInTx(ctx context.Context, tx pgx.Tx, instanceID, ownerID string) (bool, int64, error) {
	var revision int64
	var deleted bool
	var body []byte
	err := tx.QueryRow(ctx, `SELECT v.revision,v.is_deleted,p.body
FROM account_object_versions v LEFT JOIN personal_objects p ON p.service_instance_id=v.service_instance_id AND p.owner_id=v.owner_id
  AND p.object_type=v.object_type AND p.object_id=v.object_id
WHERE v.service_instance_id=$1::uuid AND v.owner_id=$2 AND v.object_type=$3 AND v.object_id='builtin_memory' FOR SHARE OF v`,
		instanceID, ownerID, personal.ObjectTypeSkillSetting).Scan(&revision, &deleted, &body)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && (deleted || len(body) == 0)) {
		// The app reader treats both an absent setting and a tombstone as the
		// existing default-on policy, with effective revision zero.
		return true, 0, nil
	}
	if err != nil {
		return false, 0, fmt.Errorf("read route personal memory setting: %w", err)
	}
	if revision < 1 || personal.ValidateObjectBody(personal.ObjectTypeSkillSetting, "builtin_memory", body) != nil {
		return false, 0, domain.NewError(domain.CodeInternal, "route personal memory setting is invalid")
	}
	var setting struct {
		Enabled bool `json:"enabled"`
	}
	if err := json.Unmarshal(body, &setting); err != nil {
		return false, 0, domain.NewError(domain.CodeInternal, "route personal memory setting is invalid")
	}
	return setting.Enabled, revision, nil
}
