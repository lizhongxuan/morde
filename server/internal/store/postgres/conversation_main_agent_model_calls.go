package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/project"
)

func validMainAgentModelCall(call app.MainConversationModelCall) bool {
	r := call.Reservation
	return r.Source == app.ModelCallRoute && r.Route != nil && r.OwnerID == r.Route.Claim.Message.ActorID &&
		r.ProjectID == r.Route.Claim.Input.ProjectID && domain.ValidModelConnectionID(r.ModelID) &&
		app.ValidDSHModelToolCallID(r.CallID) && len(r.RequestDigest) == 32 && r.ReservedTokens > 0 &&
		call.ThroughSequence >= 0 && call.ThroughSequence <= 1<<53-1 &&
		app.ValidateConversationMainAgentIdentity(r.Route.Claim, call.Identity) == nil
}

// conversationMainAgentRetryRequiresReconciliationInTx is called while the
// route retry transaction holds its message/route lock. Unsettled model or
// tool records cannot be made safe by allocating another route attempt.
// Settled receipts remain eligible for deterministic checkpoint recovery. A
// committed create_task handoff is also recoverable: the same call can read
// its committed result without creating another Task. Unknown external calls
// always block retry.
func conversationMainAgentRetryRequiresReconciliationInTx(ctx context.Context, tx pgx.Tx, messageID, actorID string) (bool, error) {
	if !domain.ValidMessageID(messageID) || !domain.ValidUserID(actorID) {
		return false, domain.InvalidArgument("route_retry", "conversation retry identity is invalid")
	}
	var pending bool
	err := tx.QueryRow(ctx, `SELECT EXISTS(
 SELECT 1 FROM conversation_main_agent_model_calls
 WHERE message_id=$1 AND actor_id=$2 AND state IN ('reserved','dispatched','unknown')
 UNION ALL
 SELECT 1 FROM conversation_main_agent_tool_calls t
 WHERE t.message_id=$1 AND t.actor_id=$2 AND t.state IN ('prepared','dispatched','unknown')
 AND NOT (t.tool_name='create_task' AND t.state IN ('dispatched','unknown') AND EXISTS (
   SELECT 1 FROM conversation_task_handoffs h JOIN conversation_message_routes r ON r.message_id=h.message_id
   WHERE h.message_id=t.message_id AND h.session_id=t.session_id AND h.call_id=t.call_id
    AND h.owner_id=t.owner_id AND h.actor_id=t.actor_id AND h.conversation_id=t.conversation_id
    AND h.authorization_version=t.authorization_version AND r.main_agent_dispatch_closed
 ))
)`, messageID, actorID).Scan(&pending)
	if err != nil {
		return false, fmt.Errorf("check unresolved main Agent calls before retry: %w", err)
	}
	return pending, nil
}

func lockMainAgentModelClaim(ctx context.Context, tx pgx.Tx, call app.MainConversationModelCall) error {
	if !validMainAgentModelCall(call) || !call.Reservation.Route.Claim.MainAgentToolsEnabled {
		return domain.InvalidArgument("main_agent_model", "model call identity is invalid")
	}
	if err := lockMainAgentCheckpointClaim(ctx, tx, call.Reservation.Route.Claim); err != nil {
		return err
	}
	var enabled bool
	var through int64
	err := tx.QueryRow(ctx, `SELECT r.main_agent_tools_enabled,h.through_sequence
FROM conversation_message_routes r JOIN conversation_main_agent_checkpoint_heads h
 ON h.service_instance_id=r.service_instance_id AND h.owner_id=r.owner_id AND h.actor_id=r.actor_id
 AND h.conversation_id=r.conversation_id AND h.session_id=$6 AND h.agent_id=$7 AND h.generation=$8
WHERE r.service_instance_id=$1::uuid AND r.owner_id=$2 AND r.actor_id=$3 AND r.conversation_id=$4 AND r.message_id=$5`,
		call.Identity.ServiceInstanceID, call.Identity.OwnerID, call.Identity.ActorID, call.Identity.ConversationID,
		call.Reservation.Route.Claim.Message.ID, call.Identity.SessionID, call.Identity.AgentID, call.Identity.Generation).
		Scan(&enabled, &through)
	if err != nil || !enabled || through < call.ThroughSequence {
		return domain.NewError(domain.CodeConflict, "main Agent model checkpoint is unavailable")
	}
	return nil
}

func validMainAgentProjectReservation(call app.ModelCallReservation, item *app.ProjectModelReservation) bool {
	if item == nil {
		return true
	}
	if call.ProjectID == "" || call.PersonalModel || item.ProjectID != call.ProjectID || item.ActorID != call.OwnerID ||
		item.Source != app.ModelCallRoute || item.TaskID != "" || item.CallID != call.CallID || item.ModelID != call.ModelID ||
		item.ReservedTokens != call.ReservedTokens || item.AccountCall.Source != call.Source ||
		item.AccountCall.OwnerID != call.OwnerID || item.AccountCall.ProjectID != call.ProjectID ||
		item.AccountCall.ModelID != call.ModelID || item.AccountCall.PersonalModel || item.AccountCall.CallID != call.CallID ||
		!bytes.Equal(item.AccountCall.RequestDigest, call.RequestDigest) || item.Usage.InputTokens < 0 || item.Usage.OutputTokens < 0 ||
		item.Usage.InputTokens > math.MaxInt64-item.Usage.OutputTokens ||
		item.Usage.InputTokens+item.Usage.OutputTokens != call.ReservedTokens || item.Rate.Validate() != nil ||
		item.Rate.ModelID != call.ModelID || item.Rate.Model != call.ProviderModel || len(item.RequestDigest) != 32 {
		return false
	}
	cost, err := item.Rate.EstimateTokenCost(item.Usage)
	return err == nil && cost > 0 && cost == item.ReservedMicros
}

func (s *Store) PrepareMainConversationModelCall(ctx context.Context, call app.MainConversationModelCall,
	projectCall *app.ProjectModelReservation) (app.MainConversationModelRecord, error) {
	var record app.MainConversationModelRecord
	r := call.Reservation
	if !validMainAgentModelCall(call) || !validMainAgentProjectReservation(r, projectCall) {
		return record, domain.InvalidArgument("main_agent_model", "model reservation is invalid")
	}
	unresolved := false
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := lockModelLedgerOwner(ctx, tx, r.OwnerID); err != nil {
			return err
		}
		if err := lockMainAgentModelClaim(ctx, tx, call); err != nil {
			return err
		}
		if err := checkModelCaller(ctx, tx, r, s.operationResultSealer.Load()); err != nil {
			return err
		}
		var priorCall, modelID, projectID, leaseOwner string
		var digest []byte
		var modelVersion time.Time
		var leaseVersion int64
		err := tx.QueryRow(ctx, `SELECT state,call_id,model_id,request_digest,model_version,COALESCE(project_id,''),
dispatch_lease_owner,dispatch_lease_version,response_ciphertext,response_digest
FROM conversation_main_agent_model_calls WHERE message_id=$1 AND session_id=$2 AND through_sequence=$3 FOR UPDATE`,
			r.Route.Claim.Message.ID, call.Identity.SessionID, call.ThroughSequence).
			Scan(&record.State, &priorCall, &modelID, &digest, &modelVersion, &projectID, &leaseOwner, &leaseVersion,
				&record.Ciphertext, &record.Digest)
		if err == nil {
			if priorCall != r.CallID || modelID != r.ModelID || projectID != r.ProjectID ||
				!bytes.Equal(digest, r.RequestDigest) || !modelVersion.Equal(r.ConnectionVersion) {
				return domain.NewError(domain.CodeIdempotencyConflict, "main Agent model request changed")
			}
			record.CallID, record.ThroughSequence = priorCall, call.ThroughSequence
			if record.State == "dispatched" && (leaseOwner != r.Route.Claim.LeaseOwner || leaseVersion != r.Route.Claim.LeaseVersion) {
				if err := markMainAgentModelUnknownInTx(ctx, tx, r); err != nil {
					return err
				}
				record.State = "unknown"
			}
			if record.State == "dispatched" || record.State == "unknown" {
				unresolved = true
			}
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("read main Agent model receipt: %w", err)
		}
		if r.ProjectID != "" && !r.PersonalModel && projectCall == nil {
			return app.ErrRouteProjectReservationRequired
		}
		if err := reserveModelCallInTx(ctx, tx, r, projectCall, s.operationResultSealer.Load()); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO conversation_main_agent_model_calls
(message_id,service_instance_id,owner_id,actor_id,conversation_id,session_id,through_sequence,authorization_version,
 project_id,source,call_id,request_digest,model_id,model_version,state)
VALUES ($1,$2::uuid,$3,$4,$5,$6,$7,$8,NULLIF($9,''),'route',$10,$11,$12,$13,'reserved')`,
			r.Route.Claim.Message.ID, call.Identity.ServiceInstanceID, call.Identity.OwnerID, call.Identity.ActorID,
			call.Identity.ConversationID, call.Identity.SessionID, call.ThroughSequence, r.Route.Claim.Authorization.Version,
			r.ProjectID, r.CallID, r.RequestDigest, r.ModelID, r.ConnectionVersion)
		if err != nil {
			return fmt.Errorf("prepare main Agent model call: %w", err)
		}
		record.State, record.CallID, record.ThroughSequence = "reserved", r.CallID, call.ThroughSequence
		return nil
	})
	if err == nil && unresolved {
		return record, domain.NewError(domain.CodeInvalidState, "main Agent model result is unconfirmed")
	}
	return record, err
}

func (s *Store) BeginMainConversationModelCall(ctx context.Context, call app.MainConversationModelCall) error {
	if !validMainAgentModelCall(call) {
		return domain.InvalidArgument("main_agent_model", "model call identity is invalid")
	}
	r := call.Reservation
	return s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := lockModelLedgerOwner(ctx, tx, r.OwnerID); err != nil {
			return err
		}
		if err := lockMainAgentModelClaim(ctx, tx, call); err != nil {
			return err
		}
		if err := checkModelCaller(ctx, tx, r, s.operationResultSealer.Load()); err != nil {
			return err
		}
		var ledgerState string
		var ledgerDigest []byte
		var ledgerPersonal bool
		err := tx.QueryRow(ctx, `SELECT state,request_digest,personal_model FROM model_call_ledger
WHERE owner_id=$1 AND source='route' AND call_id=$2 FOR UPDATE`, r.OwnerID, r.CallID).
			Scan(&ledgerState, &ledgerDigest, &ledgerPersonal)
		if err != nil || ledgerState != "dispatched" || !bytes.Equal(ledgerDigest, r.RequestDigest) || ledgerPersonal != r.PersonalModel {
			return domain.NewError(domain.CodeInvalidState, "main Agent model reservation is unavailable")
		}
		if r.ProjectID != "" && !r.PersonalModel {
			var reserved bool
			err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM project_budget_ledger WHERE project_id=$1 AND source='route'
 AND call_id=$2 AND actor_id=$3 AND model_id=$4 AND task_id IS NULL AND status='reserved')`,
				r.ProjectID, r.CallID, r.OwnerID, r.ModelID).Scan(&reserved)
			if err != nil || !reserved {
				return domain.NewError(domain.CodeInvalidState, "project main Agent model budget is unavailable")
			}
		}
		result, err := tx.Exec(ctx, `UPDATE conversation_main_agent_model_calls SET state='dispatched',
dispatch_lease_owner=$6,dispatch_lease_version=$7,updated_at=clock_timestamp()
WHERE message_id=$1 AND session_id=$2 AND through_sequence=$3 AND call_id=$4 AND request_digest=$5 AND state='reserved'`,
			r.Route.Claim.Message.ID, call.Identity.SessionID, call.ThroughSequence, r.CallID, r.RequestDigest,
			r.Route.Claim.LeaseOwner, r.Route.Claim.LeaseVersion)
		if err != nil {
			return fmt.Errorf("begin main Agent model dispatch: %w", err)
		}
		if result.RowsAffected() != 1 {
			return domain.NewError(domain.CodeConflict, "main Agent model dispatch is no longer available")
		}
		return nil
	})
}

func markMainAgentModelUnknownInTx(ctx context.Context, tx pgx.Tx, call app.ModelCallReservation) error {
	if call.ProjectID != "" && !call.PersonalModel {
		if err := markProjectModelCallUnknown(ctx, tx, call.ProjectID, call.OwnerID, string(app.ModelCallRoute), call.CallID, ""); err != nil {
			return err
		}
	} else if _, err := tx.Exec(ctx, `UPDATE model_call_ledger SET state='unknown',settled_at=clock_timestamp()
WHERE owner_id=$1 AND source='route' AND call_id=$2 AND state='dispatched'`, call.OwnerID, call.CallID); err != nil {
		return fmt.Errorf("hold unknown main Agent model usage: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE conversation_main_agent_model_calls SET state='unknown',updated_at=clock_timestamp()
WHERE message_id=$1 AND call_id=$2 AND state='dispatched'`, call.Route.Claim.Message.ID, call.CallID); err != nil {
		return fmt.Errorf("hold unknown main Agent model response: %w", err)
	}
	return nil
}

func (s *Store) SettleMainConversationModelCall(ctx context.Context, call app.MainConversationModelCall,
	ciphertext, digest []byte, usage app.ModelUsage, issued []app.MainConversationIssuedToolCall,
	decision *app.ConversationRouteDecision, unknown bool) error {
	r := call.Reservation
	if !validMainAgentModelCall(call) || unknown && (len(ciphertext) != 0 || len(digest) != 0 || len(issued) != 0 || decision != nil) ||
		!unknown && (len(ciphertext) == 0 || len(ciphertext) > 1_500_000 || len(digest) != 32 || !usage.Known ||
			usage.InputTokens < 0 || usage.OutputTokens < 0 || usage.InputTokens > math.MaxInt64-usage.OutputTokens ||
			decision != nil && !validStoredRouteDecision(*decision, r.Route.Context)) {
		return domain.InvalidArgument("main_agent_model", "model settlement is invalid")
	}
	for _, item := range issued {
		if !app.ValidDSHModelToolCallID(item.CallID) || !app.ValidDSHModelToolCallID(item.Name) || len(item.RequestDigest) != 32 {
			return domain.InvalidArgument("main_agent_model", "issued tool evidence is invalid")
		}
	}
	overBudget := false
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := lockModelLedgerOwner(ctx, tx, r.OwnerID); err != nil {
			return err
		}
		if !r.PersonalModel {
			if _, _, err := lockPlatformModelBudget(ctx, tx, r.OwnerID); err != nil {
				return err
			}
		}
		if r.ProjectID != "" && !r.PersonalModel {
			if err := lockProjectByIDInTx(ctx, tx, r.ProjectID); err != nil {
				return err
			}
		}
		var state, owner, actor, conversation, modelID, projectID, dispatchOwner string
		var requestDigest, storedDigest []byte
		var authVersion, dispatchVersion int64
		err := tx.QueryRow(ctx, `SELECT state,owner_id,actor_id,conversation_id,model_id,COALESCE(project_id,''),
request_digest,authorization_version,dispatch_lease_owner,dispatch_lease_version,response_digest
FROM conversation_main_agent_model_calls WHERE message_id=$1 AND session_id=$2 AND through_sequence=$3 AND call_id=$4 FOR UPDATE`,
			r.Route.Claim.Message.ID, call.Identity.SessionID, call.ThroughSequence, r.CallID).
			Scan(&state, &owner, &actor, &conversation, &modelID, &projectID, &requestDigest, &authVersion,
				&dispatchOwner, &dispatchVersion, &storedDigest)
		if err != nil || owner != call.Identity.OwnerID || actor != call.Identity.ActorID || conversation != call.Identity.ConversationID ||
			modelID != r.ModelID || projectID != r.ProjectID || !bytes.Equal(requestDigest, r.RequestDigest) ||
			authVersion != r.Route.Claim.Authorization.Version || dispatchOwner != r.Route.Claim.LeaseOwner ||
			dispatchVersion != r.Route.Claim.LeaseVersion {
			return domain.NewError(domain.CodeConflict, "main Agent model settlement does not match its dispatch")
		}
		if state == "settled" {
			if !unknown && bytes.Equal(storedDigest, digest) {
				return nil
			}
			return domain.NewError(domain.CodeIdempotencyConflict, "main Agent model settlement changed")
		}
		if state == "unknown" && unknown {
			return nil
		}
		if state != "dispatched" && state != "unknown" {
			return domain.NewError(domain.CodeConflict, "main Agent model call is not awaiting settlement")
		}
		var accountState string
		var reserved int64
		var personal bool
		var accountDigest []byte
		err = tx.QueryRow(ctx, `SELECT state,reserved_tokens,personal_model,request_digest FROM model_call_ledger
WHERE owner_id=$1 AND source='route' AND call_id=$2 FOR UPDATE`, r.OwnerID, r.CallID).
			Scan(&accountState, &reserved, &personal, &accountDigest)
		if err != nil || (state == "dispatched" && accountState != "dispatched") || (state == "unknown" && accountState != "unknown") ||
			personal != r.PersonalModel || !bytes.Equal(accountDigest, r.RequestDigest) {
			return domain.NewError(domain.CodeInvalidState, "main Agent account ledger is unavailable")
		}
		if !unknown && !personal && usage.InputTokens+usage.OutputTokens > reserved {
			unknown, overBudget = true, true
		}
		var cost int64
		if r.ProjectID != "" && !personal {
			var status, storedModel, currency, provider, rateModel string
			var version, inputRate, outputRate, reservedInput, reservedOutput, reservedCost int64
			err = tx.QueryRow(ctx, `SELECT status,model_id,currency,rate_provider,rate_model,rate_version,
input_micros_per_million,output_micros_per_million,reserved_input_tokens,reserved_output_tokens,reserved_micros
FROM project_budget_ledger WHERE project_id=$1 AND source='route' AND call_id=$2 AND actor_id=$3 AND task_id IS NULL FOR UPDATE`,
				r.ProjectID, r.CallID, r.OwnerID).Scan(&status, &storedModel, &currency, &provider, &rateModel, &version,
				&inputRate, &outputRate, &reservedInput, &reservedOutput, &reservedCost)
			if err != nil || (state == "dispatched" && status != "reserved") || (state == "unknown" && status != "unknown") || storedModel != r.ModelID {
				return domain.NewError(domain.CodeInvalidState, "main Agent project ledger is unavailable")
			}
			if !unknown {
				rate := project.RateSnapshot{Provider: provider, ModelID: storedModel, Model: rateModel, Currency: currency,
					Version: version, InputMicrosPerMillion: inputRate, OutputMicrosPerMillion: outputRate}
				cost, err = rate.EstimateTokenCost(project.Usage{InputTokens: usage.InputTokens, OutputTokens: usage.OutputTokens})
				if err != nil || usage.InputTokens+usage.OutputTokens == 0 || usage.InputTokens > reservedInput ||
					usage.OutputTokens > reservedOutput || cost > reservedCost {
					unknown, overBudget = true, true
				}
			}
		}
		if unknown {
			return markMainAgentModelUnknownInTx(ctx, tx, r)
		}
		if _, err := tx.Exec(ctx, `UPDATE model_call_ledger SET state='settled',input_tokens=$3,output_tokens=$4,settled_at=clock_timestamp()
WHERE owner_id=$1 AND source='route' AND call_id=$2 AND state IN ('dispatched','unknown')`,
			r.OwnerID, r.CallID, usage.InputTokens, usage.OutputTokens); err != nil {
			return fmt.Errorf("settle main Agent account usage: %w", err)
		}
		if r.ProjectID != "" && !personal {
			if _, err := tx.Exec(ctx, `UPDATE project_budget_ledger SET status='settled',actual_input_tokens=$3,actual_output_tokens=$4,
actual_micros=$5,settled_at=clock_timestamp() WHERE project_id=$1 AND source='route' AND call_id=$2 AND status IN ('reserved','unknown')`,
				r.ProjectID, r.CallID, usage.InputTokens, usage.OutputTokens, cost); err != nil {
				return fmt.Errorf("settle main Agent project usage: %w", err)
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE conversation_main_agent_model_calls SET state='settled',response_ciphertext=$4,
response_digest=$5,updated_at=clock_timestamp() WHERE message_id=$1 AND session_id=$2 AND through_sequence=$3`,
			r.Route.Claim.Message.ID, call.Identity.SessionID, call.ThroughSequence, ciphertext, digest); err != nil {
			return fmt.Errorf("save main Agent model result: %w", err)
		}
		for _, item := range issued {
			if _, err := tx.Exec(ctx, `INSERT INTO conversation_main_agent_issued_tool_calls
(message_id,session_id,actor_id,call_id,model_call_id,tool_name,request_digest) VALUES ($1,$2,$3,$4,$5,$6,$7)`,
				r.Route.Claim.Message.ID, call.Identity.SessionID, r.OwnerID, item.CallID, r.CallID, item.Name, item.RequestDigest); err != nil {
				return fmt.Errorf("record main Agent issued tool call: %w", err)
			}
		}
		if decision != nil {
			encoded, err := json.Marshal(decision)
			if err != nil {
				return domain.InvalidArgument("main_agent_model", "route decision is invalid")
			}
			phase := conversationRouteModelPhase(r.Route.Context)
			attempt := r.Route.Context.RouteAttempt
			if r.Route.Context.ResultReview != nil {
				attempt = 0
			}
			_, err = tx.Exec(ctx, `INSERT INTO conversation_route_model_calls
(message_id,service_instance_id,owner_id,actor_id,conversation_id,project_id,source,call_id,request_digest,model_id,
 model_version,state,dispatch_lease_owner,dispatch_lease_version,decision,phase,attempt)
VALUES ($1,$2::uuid,$3,$4,$5,NULLIF($6,''),'route',$7,$8,$9,$10,'settled',$11,$12,$13::jsonb,$14,$15)`,
				r.Route.Claim.Message.ID, call.Identity.ServiceInstanceID, call.Identity.OwnerID, call.Identity.ActorID,
				call.Identity.ConversationID, r.ProjectID, r.CallID, r.RequestDigest, r.ModelID, r.ConnectionVersion,
				r.Route.Claim.LeaseOwner, r.Route.Claim.LeaseVersion, encoded, phase, attempt)
			if err != nil {
				return fmt.Errorf("record main Agent route decision: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if overBudget {
		return domain.NewError(domain.CodeQuotaExceeded, "main Agent model usage exceeded its reservation")
	}
	return nil
}

func (s *Store) ValidateMainConversationModelDelivery(ctx context.Context, call app.MainConversationModelCall) error {
	if !validMainAgentModelCall(call) {
		return domain.InvalidArgument("main_agent_model", "model call identity is invalid")
	}
	return s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := lockMainAgentModelClaim(ctx, tx, call); err != nil {
			return err
		}
		if err := checkModelCaller(ctx, tx, call.Reservation, s.operationResultSealer.Load()); err != nil {
			return err
		}
		var exists bool
		err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM conversation_main_agent_model_calls
WHERE message_id=$1 AND session_id=$2 AND through_sequence=$3 AND call_id=$4 AND request_digest=$5 AND state='settled')`,
			call.Reservation.Route.Claim.Message.ID, call.Identity.SessionID, call.ThroughSequence,
			call.Reservation.CallID, call.Reservation.RequestDigest).Scan(&exists)
		if err != nil || !exists {
			return domain.NewError(domain.CodeConflict, "main Agent model result is unavailable for delivery")
		}
		return nil
	})
}

func (s *Store) RecoverMainConversationModelCall(ctx context.Context, claim app.ConversationRouteClaim,
	value app.ConversationRouteContext, identity app.ConversationMainAgentIdentity) (app.MainConversationModelRecord, error) {
	var record app.MainConversationModelRecord
	if app.ValidateConversationMainAgentIdentity(claim, identity) != nil || !claim.MainAgentToolsEnabled {
		return record, domain.InvalidArgument("main_agent_model", "model recovery identity is invalid")
	}
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := lockMainAgentCheckpointClaim(ctx, tx, claim); err != nil {
			return err
		}
		var enabled bool
		if err := tx.QueryRow(ctx, `SELECT main_agent_tools_enabled FROM conversation_message_routes WHERE message_id=$1`,
			claim.Message.ID).Scan(&enabled); err != nil || !enabled {
			return domain.NewError(domain.CodeConflict, "main Agent model contract is unavailable")
		}
		if err := checkConversationRouteModelFence(ctx, tx, app.ConversationRouteModelFence{Claim: claim, Context: value},
			value.ModelID, s.operationResultSealer.Load()); err != nil {
			return err
		}
		err := tx.QueryRow(ctx, `SELECT state,call_id,through_sequence,response_ciphertext,response_digest
FROM conversation_main_agent_model_calls WHERE message_id=$1 AND session_id=$2 AND actor_id=$3 AND state='settled'
ORDER BY through_sequence DESC LIMIT 1`, claim.Message.ID, identity.SessionID, identity.ActorID).
			Scan(&record.State, &record.CallID, &record.ThroughSequence, &record.Ciphertext, &record.Digest)
		if err != nil {
			return domain.NewError(domain.CodeInvalidState, "main Agent model result is unavailable")
		}
		return nil
	})
	return record, err
}
