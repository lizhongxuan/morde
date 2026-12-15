package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
)

type mainConversationFinalizationRecord struct {
	app.MainConversationModelRecord
	modelID, providerModel, dispatchOwner string
	requestDigest                         []byte
	modelVersion                          time.Time
	dispatchVersion                       int64
	personal                              bool
}

func (s *Store) readMainConversationModelSegmentInTx(ctx context.Context, tx pgx.Tx,
	claim app.ConversationRouteClaim, value app.ConversationRouteContext, identity app.ConversationMainAgentIdentity,
	callID string) (mainConversationFinalizationRecord, error) {
	var record mainConversationFinalizationRecord
	err := tx.QueryRow(ctx, `SELECT c.state,c.call_id,c.through_sequence,c.response_ciphertext,c.response_digest,
c.model_id,c.model_version,c.request_digest,c.dispatch_lease_owner,c.dispatch_lease_version,l.provider_model,l.personal_model
FROM conversation_main_agent_model_calls c JOIN model_call_ledger l
 ON l.owner_id=c.actor_id AND l.source=c.source AND l.call_id=c.call_id AND l.request_digest=c.request_digest
WHERE c.message_id=$1 AND c.session_id=$2 AND c.service_instance_id=$3::uuid AND c.owner_id=$4
 AND c.actor_id=$5 AND c.conversation_id=$6 AND c.authorization_version=$7
 AND c.project_id IS NOT DISTINCT FROM NULLIF($8,'') AND c.call_id=$9
 AND c.model_id=$10 AND c.state='settled' AND l.state='settled'
FOR SHARE OF c,l`, claim.Message.ID, identity.SessionID, identity.ServiceInstanceID, identity.OwnerID,
		identity.ActorID, identity.ConversationID, claim.Authorization.Version, claim.Input.ProjectID, callID, value.ModelID).
		Scan(&record.State, &record.CallID, &record.ThroughSequence, &record.Ciphertext, &record.Digest,
			&record.modelID, &record.modelVersion, &record.requestDigest, &record.dispatchOwner,
			&record.dispatchVersion, &record.providerModel, &record.personal)
	if errors.Is(err, pgx.ErrNoRows) {
		return record, domain.NewError(domain.CodeInvalidState, "main Agent model segment is unavailable")
	}
	if err != nil {
		return record, fmt.Errorf("read main Agent model segment: %w", err)
	}
	reservation := app.ModelCallReservation{Source: app.ModelCallRoute, Route: &app.ConversationRouteModelFence{Claim: claim, Context: value},
		OwnerID: identity.ActorID, ProjectID: claim.Input.ProjectID, ModelID: record.modelID, ProviderModel: record.providerModel,
		ConnectionVersion: record.modelVersion, PersonalModel: record.personal}
	if err := checkModelCaller(ctx, tx, reservation, s.operationResultSealer.Load()); err != nil {
		return record, err
	}
	if claim.Input.ProjectID != "" && !record.personal {
		var settled bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM project_budget_ledger
WHERE project_id=$1 AND actor_id=$2 AND source='route' AND call_id=$3 AND status='settled')`,
			claim.Input.ProjectID, identity.ActorID, callID).Scan(&settled); err != nil || !settled {
			return record, domain.NewError(domain.CodeInvalidState, "main Agent project usage is unavailable")
		}
	}
	return record, nil
}

func (s *Store) ReadMainConversationModelSegment(ctx context.Context, claim app.ConversationRouteClaim,
	value app.ConversationRouteContext, identity app.ConversationMainAgentIdentity, callID string) (app.MainConversationModelRecord, error) {
	var record mainConversationFinalizationRecord
	if ctx == nil || claim.ProgressContractVersion != 1 || !claim.MainAgentToolsEnabled ||
		app.ValidateConversationMainAgentIdentity(claim, identity) != nil || !app.ValidDSHModelToolCallID(callID) {
		return record.MainConversationModelRecord, domain.InvalidArgument("main_agent_output", "main Agent model segment identity is invalid")
	}
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := lockMainAgentCheckpointClaim(ctx, tx, claim); err != nil {
			return err
		}
		var err error
		record, err = s.readMainConversationModelSegmentInTx(ctx, tx, claim, value, identity, callID)
		return err
	})
	return record.MainConversationModelRecord, err
}

func (s *Store) CommitMainConversationModelOutput(ctx context.Context, claim app.ConversationRouteClaim,
	value app.ConversationRouteContext, identity app.ConversationMainAgentIdentity, head app.ConversationMainAgentCheckpointHead,
	evidence []app.MainConversationModelSegmentEvidence, decision app.ConversationRouteDecision) error {
	if ctx == nil || claim.ProgressContractVersion != 1 || !claim.MainAgentToolsEnabled ||
		app.ValidateConversationMainAgentIdentity(claim, identity) != nil || head.Through < 0 || len(head.Digest) != 32 ||
		len(evidence) == 0 || !validStoredRouteDecision(decision, value) {
		return domain.InvalidArgument("main_agent_output", "main Agent output evidence is invalid")
	}
	return s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := lockMainAgentCheckpointClaim(ctx, tx, claim); err != nil {
			return err
		}
		var actualThrough int64
		var actualDigest []byte
		if err := tx.QueryRow(ctx, `SELECT through_sequence,digest FROM conversation_main_agent_checkpoint_heads
WHERE service_instance_id=$1::uuid AND owner_id=$2 AND actor_id=$3 AND conversation_id=$4 AND session_id=$5
 AND agent_id=$6 AND generation=$7 FOR SHARE`, identity.ServiceInstanceID, identity.OwnerID, identity.ActorID,
			identity.ConversationID, identity.SessionID, identity.AgentID, identity.Generation).Scan(&actualThrough, &actualDigest); err != nil ||
			actualThrough != head.Through || !bytes.Equal(actualDigest, head.Digest) {
			return domain.NewError(domain.CodeConflict, "main Agent output checkpoint changed")
		}
		seen := make(map[string]struct{}, len(evidence))
		var last mainConversationFinalizationRecord
		previousEvent := int64(-1)
		for _, segment := range evidence {
			if !app.ValidDSHModelToolCallID(segment.CallID) || len(segment.ResponseDigest) != 32 || len(segment.CheckpointDigest) != 32 ||
				segment.ThroughSequence < 0 || segment.ThroughSequence < previousEvent || segment.EventSequence <= segment.ThroughSequence ||
				segment.EventSequence > head.Through {
				return domain.InvalidArgument("main_agent_output", "main Agent model segment ordering is invalid")
			}
			if _, duplicate := seen[segment.CallID]; duplicate {
				return domain.InvalidArgument("main_agent_output", "main Agent model segment is repeated")
			}
			seen[segment.CallID] = struct{}{}
			var err error
			last, err = s.readMainConversationModelSegmentInTx(ctx, tx, claim, value, identity, segment.CallID)
			if err != nil {
				return err
			}
			if last.ThroughSequence != segment.ThroughSequence || !bytes.Equal(last.Digest, segment.ResponseDigest) {
				return domain.NewError(domain.CodeConflict, "main Agent model segment changed")
			}
			var pageFound bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM conversation_main_agent_checkpoint_pages
WHERE service_instance_id=$1::uuid AND owner_id=$2 AND actor_id=$3 AND conversation_id=$4 AND session_id=$5
 AND digest=$6 AND $7 BETWEEN from_sequence AND through_sequence)`,
				identity.ServiceInstanceID, identity.OwnerID, identity.ActorID, identity.ConversationID, identity.SessionID,
				segment.CheckpointDigest, segment.EventSequence).Scan(&pageFound); err != nil || !pageFound {
				return domain.NewError(domain.CodeConflict, "main Agent segment checkpoint is unavailable")
			}
			previousEvent = segment.EventSequence
		}
		encoded, err := json.Marshal(decision)
		if err != nil {
			return domain.InvalidArgument("main_agent_output", "main Agent decision is invalid")
		}
		phase, attempt := conversationRouteModelPhase(value), value.RouteAttempt
		if value.ResultReview != nil {
			attempt = 0
		}
		result, err := tx.Exec(ctx, `INSERT INTO conversation_route_model_calls
(message_id,service_instance_id,owner_id,actor_id,conversation_id,project_id,source,call_id,request_digest,model_id,
 model_version,state,dispatch_lease_owner,dispatch_lease_version,decision,phase,attempt)
VALUES ($1,$2::uuid,$3,$4,$5,NULLIF($6,''),'route',$7,$8,$9,$10,'settled',$11,$12,$13::jsonb,$14,$15)
ON CONFLICT (message_id,phase,attempt) DO NOTHING`, claim.Message.ID, identity.ServiceInstanceID, identity.OwnerID,
			identity.ActorID, identity.ConversationID, claim.Input.ProjectID, last.CallID, last.requestDigest, last.modelID,
			last.modelVersion, last.dispatchOwner, last.dispatchVersion, encoded, phase, attempt)
		if err != nil {
			return fmt.Errorf("commit verified main Agent decision: %w", err)
		}
		if result.RowsAffected() == 0 {
			var savedCall string
			var savedJSON []byte
			if err := tx.QueryRow(ctx, `SELECT call_id,decision FROM conversation_route_model_calls
WHERE message_id=$1 AND phase=$2 AND attempt=$3 AND state='settled' FOR SHARE`, claim.Message.ID, phase, attempt).
				Scan(&savedCall, &savedJSON); err != nil || savedCall != last.CallID {
				return domain.NewError(domain.CodeConflict, "main Agent decision changed")
			}
			var saved app.ConversationRouteDecision
			if json.Unmarshal(savedJSON, &saved) != nil || !reflect.DeepEqual(saved, decision) {
				return domain.NewError(domain.CodeConflict, "main Agent decision changed")
			}
		}
		return nil
	})
}
