package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
)

func mainAgentTurnNeedsPrivacyFence(claim app.ConversationRouteClaim) bool {
	return claim.ExecutionVersion == app.ConversationRouteExecutionVersionMainAgent && claim.MainAgentToolsEnabled &&
		claim.ProgressContractVersion == 1 && claim.Input.ResultReviewID == "" &&
		claim.Input.ResponseMode != app.ConversationResponseLongForm
}

func mainAgentTurnAuthorizationDigest(claim app.ConversationRouteClaim) ([]byte, error) {
	data, err := json.Marshal(claim.Authorization)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(data)
	return digest[:], nil
}

// BeginMainAgentTurnPrivacyFence persists no preference text. Existing rows
// never adopt a new token or silently replace the versions that DSH saw.
func (s *Store) BeginMainAgentTurnPrivacyFence(ctx context.Context, claim app.ConversationRouteClaim,
	preferences *app.ConversationRoutePersonalPreferenceSnapshot) error {
	if ctx == nil || !mainAgentTurnNeedsPrivacyFence(claim) {
		return domain.InvalidArgument("turn_privacy", "main Agent privacy fence is unavailable")
	}
	digest, err := mainAgentTurnAuthorizationDigest(claim)
	if err != nil {
		return err
	}
	var encoded []byte
	if preferences != nil && len(preferences.Items) > 0 {
		value := mainAgentReplyPreferenceFence{SettingsRevision: preferences.SettingsRevision,
			DataWatermark: preferences.DataWatermark, Items: make([]mainAgentReplyPreferenceItem, 0, len(preferences.Items))}
		for _, item := range preferences.Items {
			value.Items = append(value.Items, mainAgentReplyPreferenceItem{ID: item.ObjectID, Revision: item.Revision})
		}
		encoded, err = json.Marshal(value)
		if err != nil || len(encoded) > 4096 {
			return domain.InvalidArgument("turn_privacy", "main Agent preference fence is invalid")
		}
	}
	return s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := lockMainAgentCheckpointClaimWithoutPrivacyFence(ctx, tx, claim); err != nil {
			return err
		}
		mainIdentity := app.ConversationMainAgentIdentityForClaim(claim)
		if len(encoded) != 0 {
			if err := requireConversationRouteScope(ctx, tx, claim, identity.ScopeTaskRead); err != nil {
				return errors.Join(app.ErrMainAgentReplyAuthorizationChanged, err)
			}
			if err := lockConversationRoutePersonalPreferences(ctx, tx, claim,
				app.ConversationRouteSnapshot{Context: app.ConversationRouteContext{PersonalPreferences: preferences}}); err != nil {
				return mainAgentTurnPrivacyError(err)
			}
		}
		_, err := tx.Exec(ctx, `INSERT INTO main_agent_turn_privacy_fences
(message_id,service_instance_id,owner_id,actor_id,conversation_id,project_id,session_id,agent_id,agent_generation,
 authorization_version,authorization_digest,authorization_token_id,preferences)
VALUES ($1,$2::uuid,$3,$4,$5,NULLIF($6,''),$7,$8,$9,$10,$11,$12,$13::jsonb) ON CONFLICT (message_id) DO NOTHING`,
			claim.Message.ID, mainIdentity.ServiceInstanceID, mainIdentity.OwnerID, mainIdentity.ActorID, mainIdentity.ConversationID,
			claim.Input.ProjectID, mainIdentity.SessionID, mainIdentity.AgentID, mainIdentity.Generation, claim.Authorization.Version,
			digest, claim.Authorization.TokenID, encoded)
		if err != nil {
			return fmt.Errorf("persist main Agent privacy fence: %w", err)
		}
		return lockMainAgentTurnPrivacyFenceInTx(ctx, tx, claim)
	})
}

func mainAgentTurnPrivacyError(err error) error {
	switch domain.CodeOf(err) {
	case domain.CodeConflict, domain.CodeNotFound, domain.CodeForbidden, domain.CodeUnauthenticated:
		return errors.Join(app.ErrMainAgentReplyPrivacyChanged, err)
	default:
		return err
	}
}

func lockMainAgentTurnPrivacyFenceInTx(ctx context.Context, tx pgx.Tx, claim app.ConversationRouteClaim) error {
	if !mainAgentTurnNeedsPrivacyFence(claim) {
		return nil
	}
	mainIdentity := app.ConversationMainAgentIdentityForClaim(claim)
	var storedDigest, encoded []byte
	var state string
	err := tx.QueryRow(ctx, `SELECT authorization_digest,preferences,state FROM main_agent_turn_privacy_fences
WHERE message_id=$1 AND service_instance_id=$2::uuid AND owner_id=$3 AND actor_id=$4 AND conversation_id=$5
 AND project_id IS NOT DISTINCT FROM NULLIF($6,'') AND session_id=$7 AND agent_id=$8 AND agent_generation=$9
 AND authorization_version=$10 FOR UPDATE`, claim.Message.ID, mainIdentity.ServiceInstanceID, mainIdentity.OwnerID,
		mainIdentity.ActorID, mainIdentity.ConversationID, claim.Input.ProjectID, mainIdentity.SessionID, mainIdentity.AgentID,
		mainIdentity.Generation, claim.Authorization.Version).Scan(&storedDigest, &encoded, &state)
	if errors.Is(err, pgx.ErrNoRows) {
		var existing bool
		if lookupErr := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM main_agent_turn_privacy_fences WHERE message_id=$1)`,
			claim.Message.ID).Scan(&existing); lookupErr != nil {
			return fmt.Errorf("inspect main Agent privacy fence identity: %w", lookupErr)
		}
		if existing {
			return errors.Join(app.ErrMainAgentReplyAuthorizationChanged, domain.NewError(domain.CodeForbidden, "main Agent privacy fence identity changed"))
		}
		return domain.NewError(domain.CodeInvalidState, "main Agent privacy fence is unavailable")
	}
	if err != nil {
		return fmt.Errorf("lock main Agent privacy fence: %w", err)
	}
	digest, err := mainAgentTurnAuthorizationDigest(claim)
	if err != nil || !bytes.Equal(storedDigest, digest) || state != "active" {
		return errors.Join(app.ErrMainAgentReplyAuthorizationChanged, domain.NewError(domain.CodeForbidden, "main Agent authorization fence changed"))
	}
	if len(encoded) == 0 || string(encoded) == "null" {
		return nil
	}
	var value mainAgentReplyPreferenceFence
	if err := json.Unmarshal(encoded, &value); err != nil || len(value.Items) == 0 || len(value.Items) > 8 ||
		value.SettingsRevision < 0 || value.DataWatermark < 0 {
		return errors.Join(app.ErrMainAgentReplyIntegrityInvalid, domain.NewError(domain.CodeInvalidState, "main Agent privacy fence is invalid"))
	}
	if err := requireConversationRouteScope(ctx, tx, claim, identity.ScopeTaskRead); err != nil {
		return errors.Join(app.ErrMainAgentReplyAuthorizationChanged, err)
	}
	preferences := &app.ConversationRoutePersonalPreferenceSnapshot{OwnerID: claim.Message.OwnerID,
		ConversationID: claim.Message.ConversationID, CredentialKind: identity.Kind(claim.Authorization.Kind),
		TokenID: claim.Authorization.TokenID, AuthorizationVersion: claim.Authorization.Version,
		MemoryEnabled: true, SettingsRevision: value.SettingsRevision, DataWatermark: value.DataWatermark}
	for _, item := range value.Items {
		preferences.Items = append(preferences.Items, app.ConversationRoutePersonalPreference{ObjectID: item.ID, Revision: item.Revision, Content: "verified"})
	}
	return mainAgentTurnPrivacyError(lockConversationRoutePersonalPreferences(ctx, tx, claim,
		app.ConversationRouteSnapshot{Context: app.ConversationRouteContext{PersonalPreferences: preferences}}))
}

func (s *Store) CheckExistingMainAgentTurnPrivacyFence(ctx context.Context, claim app.ConversationRouteClaim) (bool, error) {
	if ctx == nil || !mainAgentTurnNeedsPrivacyFence(claim) {
		return false, nil
	}
	var found bool
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM main_agent_turn_privacy_fences
WHERE message_id=$1 AND service_instance_id=$2::uuid AND owner_id=$3 AND actor_id=$4 AND conversation_id=$5)`,
			claim.Message.ID, claim.ServiceInstanceID, claim.Message.OwnerID, claim.Message.ActorID, claim.Message.ConversationID).Scan(&found); err != nil {
			return fmt.Errorf("find main Agent privacy fence: %w", err)
		}
		if !found {
			return nil
		}
		return lockMainAgentCheckpointClaim(ctx, tx, claim)
	})
	return found, err
}

// lockMainAgentSessionGenerationInTx proves that this route claim still owns
// the privacy epoch captured when it leased the serialized conversation
// session. A revocation increments the same row while holding the conversation
// lock, so no stale claim can use the previous DSH session after that commit.
func lockMainAgentSessionGenerationInTx(ctx context.Context, tx pgx.Tx, claim app.ConversationRouteClaim) error {
	if claim.ExecutionVersion != app.ConversationRouteExecutionVersionMainAgent {
		return nil
	}
	if claim.MainAgentSessionGeneration < 1 || claim.MainAgentSessionLeaseVersion < 1 {
		return domain.NewError(domain.CodeInvalidState, "main Agent session generation is unavailable")
	}
	var generation int64
	err := tx.QueryRow(ctx, `SELECT session_generation FROM conversation_main_agent_session_leases
WHERE service_instance_id=$1::uuid AND owner_id=$2 AND actor_id=$3 AND conversation_id=$4
 AND active_message_id=$5 AND lease_owner=$6 AND lease_version=$7 AND lease_expires_at>clock_timestamp()
FOR SHARE`, claim.ServiceInstanceID, claim.Message.OwnerID, claim.Message.ActorID, claim.Message.ConversationID,
		claim.Message.ID, claim.LeaseOwner, claim.MainAgentSessionLeaseVersion).Scan(&generation)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.NewError(domain.CodeConflict, "main Agent session lease is no longer current")
	}
	if err != nil {
		return fmt.Errorf("lock main Agent session generation: %w", err)
	}
	if generation != claim.MainAgentSessionGeneration {
		return errors.Join(app.ErrMainAgentReplyPrivacyChanged,
			domain.NewError(domain.CodeConflict, "main Agent privacy context changed during this turn"))
	}
	return nil
}

var _ app.MainAgentTurnPrivacyFence = (*Store)(nil)
