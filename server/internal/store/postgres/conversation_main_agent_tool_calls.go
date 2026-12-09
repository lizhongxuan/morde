package postgres

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
)

func validMainAgentToolCall(call app.MainConversationToolCall) bool {
	return app.ValidateConversationMainAgentIdentity(call.Claim, call.Identity) == nil &&
		call.ThroughSequence >= 0 && call.ThroughSequence <= 1<<53-1 &&
		app.ValidDSHModelToolCallID(call.Call.CallID) && app.ValidDSHModelToolCallID(call.Call.Name) &&
		(call.ModelCallID == "" || app.ValidDSHModelToolCallID(call.ModelCallID)) && len(call.RequestDigest) == 32
}

// lockMainAgentToolDispatch holds the same route and session locks as the
// checkpoint writer and MA05 handoff. Callers decide whether a closed fence
// is permissible for replay or settlement; it is never permissible for a
// new dispatch.
func lockMainAgentToolDispatch(ctx context.Context, tx pgx.Tx, call app.MainConversationToolCall) (bool, error) {
	if !validMainAgentToolCall(call) {
		return false, domain.InvalidArgument("main_agent_tool", "tool call identity is invalid")
	}
	if err := lockMainAgentCheckpointClaim(ctx, tx, call.Claim); err != nil {
		return false, err
	}
	if _, err := requireOwnerExecutionEnabled(ctx, tx, call.Identity.ActorID, nil); err != nil {
		return false, err
	}
	if call.Call.Name == "morde_web_search" || call.Call.Name == "morde_web_read" {
		if err := requireConversationRouteScope(ctx, tx, call.Claim, identity.ScopeTaskRead); err != nil {
			if domain.CodeOf(err) == domain.CodeForbidden {
				return false, app.ErrMainAgentToolDenied
			}
			return false, err
		}
	}
	var closed, enabled bool
	err := tx.QueryRow(ctx, `SELECT main_agent_dispatch_closed,main_agent_tools_enabled FROM conversation_message_routes
WHERE service_instance_id=$1::uuid AND message_id=$2 AND owner_id=$3 AND actor_id=$4 AND conversation_id=$5`,
		call.Identity.ServiceInstanceID, call.Claim.Message.ID, call.Identity.OwnerID, call.Identity.ActorID,
		call.Identity.ConversationID).Scan(&closed, &enabled)
	if err != nil || !enabled || !call.Claim.MainAgentToolsEnabled {
		return false, domain.NewError(domain.CodeConflict, "main Agent dispatch fence is unavailable")
	}
	var checkpointThrough int64
	err = tx.QueryRow(ctx, `SELECT through_sequence FROM conversation_main_agent_checkpoint_heads
WHERE service_instance_id=$1::uuid AND owner_id=$2 AND actor_id=$3 AND conversation_id=$4 AND session_id=$5
  AND agent_id=$6 AND generation=$7`, call.Identity.ServiceInstanceID, call.Identity.OwnerID, call.Identity.ActorID,
		call.Identity.ConversationID, call.Identity.SessionID, call.Identity.AgentID, call.Identity.Generation).Scan(&checkpointThrough)
	if err != nil || checkpointThrough < call.ThroughSequence {
		return false, domain.NewError(domain.CodeConflict, "main Agent checkpoint is not current")
	}
	return closed, nil
}

func (s *Store) PrepareMainConversationToolCall(ctx context.Context, call app.MainConversationToolCall) (app.MainConversationToolRecord, error) {
	var record app.MainConversationToolRecord
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		closed, err := lockMainAgentToolDispatch(ctx, tx, call)
		if err != nil {
			return err
		}
		var issuedModel, issuedName string
		var issuedDigest []byte
		err = tx.QueryRow(ctx, `SELECT i.model_call_id,i.tool_name,i.request_digest
FROM conversation_main_agent_issued_tool_calls i
JOIN conversation_main_agent_model_calls m ON m.actor_id=i.actor_id AND m.call_id=i.model_call_id
WHERE i.message_id=$1 AND i.session_id=$2 AND i.actor_id=$3 AND i.call_id=$4
  AND m.state='settled' AND m.service_instance_id=$5::uuid AND m.owner_id=$6 AND m.conversation_id=$7`,
			call.Claim.Message.ID, call.Identity.SessionID, call.Identity.ActorID, call.Call.CallID,
			call.Identity.ServiceInstanceID, call.Identity.OwnerID, call.Identity.ConversationID).
			Scan(&issuedModel, &issuedName, &issuedDigest)
		if err != nil || (call.ModelCallID != "" && issuedModel != call.ModelCallID) || issuedName != call.Call.Name || !bytes.Equal(issuedDigest, call.RequestDigest) {
			return domain.NewError(domain.CodeForbidden, "tool call was not issued by the authorized model response")
		}
		record.ModelCallID = issuedModel
		var modelID, name, leaseOwner string
		var digest []byte
		var authVersion, through, leaseVersion int64
		err = tx.QueryRow(ctx, `SELECT state,model_call_id,tool_name,request_digest,authorization_version,
checkpoint_through_sequence,dispatch_lease_owner,dispatch_lease_version,response_ciphertext,response_digest
FROM conversation_main_agent_tool_calls WHERE message_id=$1 AND session_id=$2 AND call_id=$3 FOR UPDATE`,
			call.Claim.Message.ID, call.Identity.SessionID, call.Call.CallID).
			Scan(&record.State, &modelID, &name, &digest, &authVersion, &through, &leaseOwner, &leaseVersion,
				&record.Ciphertext, &record.Digest)
		if err == nil {
			if modelID != issuedModel || name != call.Call.Name || !bytes.Equal(digest, call.RequestDigest) ||
				authVersion != call.Claim.Authorization.Version || through > call.ThroughSequence {
				return domain.NewError(domain.CodeIdempotencyConflict, "tool call identity was used differently")
			}
			if record.State == "prepared" && closed {
				return app.ErrMainAgentDispatchClosed
			}
			if record.State == "dispatched" && (leaseOwner != call.Claim.LeaseOwner || leaseVersion != call.Claim.LeaseVersion) {
				_, err = tx.Exec(ctx, `UPDATE conversation_main_agent_tool_calls SET state='unknown',updated_at=clock_timestamp()
WHERE message_id=$1 AND session_id=$2 AND call_id=$3 AND state='dispatched'`, call.Claim.Message.ID,
					call.Identity.SessionID, call.Call.CallID)
				if err != nil {
					return fmt.Errorf("mark interrupted main Agent tool unknown: %w", err)
				}
				record.State = "unknown"
			}
			record.DispatchLeaseOwner, record.DispatchLeaseVersion = leaseOwner, leaseVersion
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("read main Agent tool receipt: %w", err)
		}
		if closed {
			return app.ErrMainAgentDispatchClosed
		}
		_, err = tx.Exec(ctx, `INSERT INTO conversation_main_agent_tool_calls
(message_id,service_instance_id,owner_id,actor_id,conversation_id,session_id,checkpoint_through_sequence,
 authorization_version,project_id,call_id,model_call_id,tool_name,request_digest,state)
VALUES ($1,$2::uuid,$3,$4,$5,$6,$7,$8,NULLIF($9,''),$10,$11,$12,$13,'prepared')`,
			call.Claim.Message.ID, call.Identity.ServiceInstanceID, call.Identity.OwnerID, call.Identity.ActorID,
			call.Identity.ConversationID, call.Identity.SessionID, call.ThroughSequence, call.Claim.Authorization.Version,
			call.Claim.Input.ProjectID, call.Call.CallID, issuedModel, call.Call.Name, call.RequestDigest)
		if err != nil {
			return fmt.Errorf("prepare main Agent tool call: %w", err)
		}
		record.State = "prepared"
		return nil
	})
	return record, err
}

func (s *Store) BeginMainConversationToolCall(ctx context.Context, call app.MainConversationToolCall) error {
	if !app.ValidDSHModelToolCallID(call.ModelCallID) {
		return domain.InvalidArgument("main_agent_tool", "model call identity is invalid")
	}
	return s.WithTx(ctx, func(tx pgx.Tx) error {
		closed, err := lockMainAgentToolDispatch(ctx, tx, call)
		if err != nil {
			return err
		}
		if closed {
			return app.ErrMainAgentDispatchClosed
		}
		result, err := tx.Exec(ctx, `UPDATE conversation_main_agent_tool_calls SET state='dispatched',
dispatch_lease_owner=$6,dispatch_lease_version=$7,updated_at=clock_timestamp()
WHERE message_id=$1 AND session_id=$2 AND call_id=$3 AND tool_name=$4 AND request_digest=$5
  AND state='prepared' AND authorization_version=$8`, call.Claim.Message.ID, call.Identity.SessionID,
			call.Call.CallID, call.Call.Name, call.RequestDigest, call.Claim.LeaseOwner, call.Claim.LeaseVersion,
			call.Claim.Authorization.Version)
		if err != nil {
			return fmt.Errorf("begin main Agent tool dispatch: %w", err)
		}
		if result.RowsAffected() != 1 {
			return domain.NewError(domain.CodeConflict, "tool dispatch is no longer available")
		}
		return nil
	})
}

func (s *Store) SettleMainConversationToolCall(ctx context.Context, call app.MainConversationToolCall,
	ciphertext, digest, renderedDigest []byte, unknown bool) error {
	if !validMainAgentToolCall(call) || !app.ValidDSHModelToolCallID(call.ModelCallID) || unknown && (len(ciphertext) != 0 || len(digest) != 0 || len(renderedDigest) != 0) ||
		!unknown && (len(ciphertext) == 0 || len(ciphertext) > 1_500_000 || len(digest) != 32 || len(renderedDigest) != 32) {
		return domain.InvalidArgument("main_agent_tool", "tool settlement is invalid")
	}
	return s.WithTx(ctx, func(tx pgx.Tx) error {
		var state, owner, actor, conversation, modelID, name, dispatchOwner string
		var authVersion, dispatchVersion int64
		var storedRequest, storedDigest, storedRendered []byte
		err := tx.QueryRow(ctx, `SELECT state,owner_id,actor_id,conversation_id,model_call_id,tool_name,
request_digest,authorization_version,dispatch_lease_owner,dispatch_lease_version,response_digest,rendered_result_digest
FROM conversation_main_agent_tool_calls WHERE message_id=$1 AND session_id=$2 AND call_id=$3 FOR UPDATE`,
			call.Claim.Message.ID, call.Identity.SessionID, call.Call.CallID).
			Scan(&state, &owner, &actor, &conversation, &modelID, &name, &storedRequest, &authVersion,
				&dispatchOwner, &dispatchVersion, &storedDigest, &storedRendered)
		if err != nil || owner != call.Identity.OwnerID || actor != call.Identity.ActorID ||
			conversation != call.Identity.ConversationID || modelID != call.ModelCallID || name != call.Call.Name ||
			!bytes.Equal(storedRequest, call.RequestDigest) || authVersion != call.Claim.Authorization.Version ||
			call.DispatchLeaseOwner == "" || call.DispatchLeaseVersion < 1 ||
			dispatchOwner != call.DispatchLeaseOwner || dispatchVersion != call.DispatchLeaseVersion {
			return domain.NewError(domain.CodeConflict, "tool settlement does not match the dispatch")
		}
		if state == "settled" {
			if !unknown && bytes.Equal(storedDigest, digest) && bytes.Equal(storedRendered, renderedDigest) {
				return nil
			}
			return domain.NewError(domain.CodeIdempotencyConflict, "tool settlement was already recorded differently")
		}
		if state == "unknown" && unknown {
			return nil
		}
		if state != "dispatched" && state != "unknown" {
			return domain.NewError(domain.CodeConflict, "tool is not awaiting settlement")
		}
		if unknown {
			_, err = tx.Exec(ctx, `UPDATE conversation_main_agent_tool_calls SET state='unknown',updated_at=clock_timestamp()
WHERE message_id=$1 AND session_id=$2 AND call_id=$3`, call.Claim.Message.ID, call.Identity.SessionID, call.Call.CallID)
		} else {
			_, err = tx.Exec(ctx, `UPDATE conversation_main_agent_tool_calls SET state='settled',response_ciphertext=$4,
response_digest=$5,rendered_result_digest=$6,updated_at=clock_timestamp()
WHERE message_id=$1 AND session_id=$2 AND call_id=$3`, call.Claim.Message.ID, call.Identity.SessionID,
				call.Call.CallID, ciphertext, digest, renderedDigest)
		}
		if err != nil {
			return fmt.Errorf("settle main Agent tool: %w", err)
		}
		return nil
	})
}

func (s *Store) ValidateMainConversationToolDelivery(ctx context.Context, call app.MainConversationToolCall) error {
	return s.WithTx(ctx, func(tx pgx.Tx) error {
		_, err := lockMainAgentToolDispatch(ctx, tx, call)
		if err != nil {
			return err
		}
		var exists bool
		err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM conversation_main_agent_tool_calls
WHERE message_id=$1 AND session_id=$2 AND call_id=$3 AND tool_name=$4 AND request_digest=$5
  AND authorization_version=$6 AND state IN ('settled','unknown'))`, call.Claim.Message.ID,
			call.Identity.SessionID, call.Call.CallID, call.Call.Name, call.RequestDigest, call.Claim.Authorization.Version).Scan(&exists)
		if err != nil || !exists {
			return domain.NewError(domain.CodeConflict, "tool result is unavailable for delivery")
		}
		return nil
	})
}

// mainConversationToolResultInTx opens a settled result only when the exact
// rendered output was also committed in a checkpoint page of this session.
// The caller must already hold the route lock and must revalidate the target
// business object within the same transaction before making a decision.
func (s *Store) mainConversationToolResultInTx(ctx context.Context, tx pgx.Tx, claim app.ConversationRouteClaim,
	callID, name string) (app.AgentToolResult, error) {
	if !app.ValidDSHModelToolCallID(callID) || !app.ValidDSHModelToolCallID(name) {
		return app.AgentToolResult{}, domain.InvalidArgument("tool_call", "tool evidence identity is invalid")
	}
	identity := app.ConversationMainAgentIdentityForClaim(claim)
	if err := lockMainAgentCheckpointClaim(ctx, tx, claim); err != nil {
		return app.AgentToolResult{}, err
	}
	call := app.MainConversationToolCall{Claim: claim, Identity: identity, Call: app.ModelToolCall{CallID: callID, Name: name}}
	record := app.MainConversationToolRecord{State: "settled"}
	err := tx.QueryRow(ctx, `SELECT t.model_call_id,t.request_digest,t.response_ciphertext,t.response_digest
FROM conversation_main_agent_tool_calls t
JOIN conversation_main_agent_tool_checkpoint_results r
  ON r.message_id=t.message_id AND r.session_id=t.session_id AND r.call_id=t.call_id
JOIN conversation_main_agent_checkpoint_pages p
  ON p.service_instance_id=t.service_instance_id AND p.owner_id=t.owner_id AND p.actor_id=t.actor_id
 AND p.conversation_id=t.conversation_id AND p.session_id=t.session_id AND p.digest=r.checkpoint_digest
 AND r.result_event_sequence BETWEEN p.from_sequence AND p.through_sequence
WHERE t.service_instance_id=$1::uuid AND t.owner_id=$2 AND t.actor_id=$3 AND t.conversation_id=$4
  AND t.message_id=$5 AND t.session_id=$6 AND t.call_id=$7 AND t.tool_name=$8
  AND t.authorization_version=$9 AND t.state='settled'
  AND t.rendered_result_digest=r.rendered_result_digest
  AND r.result_event_sequence>t.checkpoint_through_sequence`, identity.ServiceInstanceID, identity.OwnerID,
		identity.ActorID, identity.ConversationID, claim.Message.ID, identity.SessionID, callID, name,
		claim.Authorization.Version).Scan(&call.ModelCallID, &call.RequestDigest, &record.Ciphertext, &record.Digest)
	if errors.Is(err, pgx.ErrNoRows) {
		return app.AgentToolResult{}, domain.NewError(domain.CodeConflict, "checkpointed tool evidence is unavailable")
	}
	if err != nil {
		return app.AgentToolResult{}, fmt.Errorf("read checkpointed main Agent tool result: %w", err)
	}
	record.ModelCallID = call.ModelCallID
	return app.OpenMainConversationToolResult(s.operationResultSealer.Load(), call, record)
}
