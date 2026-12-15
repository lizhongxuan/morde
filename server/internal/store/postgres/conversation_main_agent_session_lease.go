package postgres

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
)

func releaseConversationMainAgentSessionLeaseInTx(ctx context.Context, tx pgx.Tx, claim app.ConversationRouteClaim) error {
	if claim.ExecutionVersion != app.ConversationRouteExecutionVersionMainAgent || claim.MainAgentSessionLeaseVersion < 1 {
		return nil
	}
	result, err := tx.Exec(ctx, `UPDATE conversation_main_agent_session_leases
SET active_message_id=NULL,lease_owner='',lease_expires_at=NULL,updated_at=clock_timestamp()
WHERE service_instance_id=$1::uuid AND owner_id=$2 AND actor_id=$3 AND conversation_id=$4
  AND active_message_id=$5 AND lease_owner=$6 AND lease_version=$7`,
		claim.ServiceInstanceID, claim.Message.OwnerID, claim.Message.ActorID, claim.Message.ConversationID,
		claim.Message.ID, claim.LeaseOwner, claim.MainAgentSessionLeaseVersion)
	if err != nil {
		return fmt.Errorf("release main Agent conversation session lease: %w", err)
	}
	if result.RowsAffected() != 1 {
		return domain.NewError(domain.CodeConflict, "main Agent conversation session lease is no longer current")
	}
	return nil
}
