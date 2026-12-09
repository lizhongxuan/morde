package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/project"
	"morde/server/internal/domain/task"
)

const turnGateColumns = `id,service_instance_id::text,owner_id,actor_id,conversation_id,COALESCE(project_id,''),message_id,
session_id,call_id,model_call_id,tool_name,request_digest,authorization_version,authorization_digest,route_input_digest,
actor_execution_epoch,checkpoint_through_sequence,checkpoint_digest,version,kind,status,question,approval,
COALESCE(host_id,''),COALESCE(host_owner_id,''),COALESCE(host_owner_execution_epoch,0),
COALESCE(host_runtime_generation,0),COALESCE(host_runtime_instance_id,''),COALESCE(host_control_version,0),
COALESCE(host_member_grant_version::text,''),COALESCE(project_host_resource_version,0),
expires_at,responded_at,response_ciphertext,response_digest`

const maxPendingConversationTurnGates = 32
const conversationTurnGateAskUserToolName = "ask_user"

func validTurnGateQuestion(value string) bool {
	return utf8.ValidString(value) && !strings.ContainsRune(value, '\x00') && strings.TrimSpace(value) != "" && utf8.RuneCountInString(value) <= 4096
}

func scanConversationTurnGate(row pgx.Row) (app.ConversationTurnGate, error) {
	var value app.ConversationTurnGate
	var approval []byte
	var expires, responded pgtype.Timestamptz
	err := row.Scan(&value.ID, &value.ServiceInstanceID, &value.OwnerID, &value.ActorID, &value.ConversationID,
		&value.ProjectID, &value.MessageID, &value.SessionID, &value.CallID, &value.ModelCallID, &value.ToolName,
		&value.RequestDigest, &value.AuthorizationVersion, &value.AuthorizationDigest, &value.RouteInputDigest,
		&value.ActorExecutionEpoch, &value.CheckpointThrough, &value.CheckpointDigest, &value.Version, &value.Kind, &value.Status, &value.Question,
		&approval, &value.Host.ID, &value.Host.OwnerID, &value.Host.OwnerExecutionEpoch, &value.Host.RuntimeGeneration,
		&value.Host.RuntimeInstanceID, &value.Host.ControlVersion, &value.Host.MemberGrantVersion,
		&value.Host.ProjectResourceVersion, &expires, &responded, &value.ResponseCiphertext, &value.ResponseDigest)
	if err != nil {
		return app.ConversationTurnGate{}, err
	}
	if json.Unmarshal(approval, &value.Approval) != nil {
		return app.ConversationTurnGate{}, domain.NewError(domain.CodeInvalidState, "Turn request display is invalid")
	}
	if expires.Valid {
		value.ExpiresAt = &expires.Time
	}
	if responded.Valid {
		value.RespondedAt = &responded.Time
	}
	return value, nil
}

func turnGateDigest(value any) ([]byte, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(data)
	return digest[:], nil
}

func turnGateTimesEqual(left, right *time.Time) bool {
	return left == nil && right == nil || left != nil && right != nil && left.Equal(*right)
}

// ListPendingConversationTurnGates returns bounded, exact-message pending
// requests after rechecking the current conversation, token and target fence.
func (s *Store) ListPendingConversationTurnGates(ctx context.Context, principal identity.Principal,
	conversationID, messageID string) ([]app.ConversationTurnGate, error) {
	if ctx == nil || !domain.ValidUserID(principal.UserID) || !domain.ValidConversationID(conversationID) ||
		!domain.ValidMessageID(messageID) || !principal.HasScope(identity.ScopeTaskControl) ||
		(principal.Kind != identity.KindSession && principal.Kind != identity.KindClient) {
		return nil, domain.InvalidArgument("turn_gate", "Turn request identity is invalid")
	}
	var values []app.ConversationTurnGate
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+turnGateColumns+` FROM conversation_turn_gates g
WHERE g.actor_id=$1 AND g.conversation_id=$2 AND g.message_id=$3 AND g.status='pending'
 AND EXISTS(SELECT 1 FROM conversation_message_routes r WHERE r.service_instance_id=g.service_instance_id
   AND r.message_id=g.message_id AND r.owner_id=g.owner_id AND r.actor_id=g.actor_id AND r.conversation_id=g.conversation_id
   AND r.state='waiting_user' AND r.main_agent_tools_enabled AND r.main_agent_dispatch_closed=false)
ORDER BY g.version DESC LIMIT $4`, principal.UserID, conversationID, messageID, maxPendingConversationTurnGates+1)
		if err != nil {
			return fmt.Errorf("list pending Turn requests: %w", err)
		}
		pending := make([]app.ConversationTurnGate, 0, maxPendingConversationTurnGates)
		for rows.Next() {
			value, err := scanConversationTurnGate(rows)
			if err != nil {
				rows.Close()
				return fmt.Errorf("read pending Turn request: %w", err)
			}
			pending = append(pending, value)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return fmt.Errorf("iterate pending Turn requests: %w", err)
		}
		rows.Close()
		if len(pending) > maxPendingConversationTurnGates {
			return domain.NewError(domain.CodeResultTooLarge, "too many pending requests are attached to this message")
		}
		values = make([]app.ConversationTurnGate, 0, len(pending))
		for _, peek := range pending {
			if _, _, err := lockTurnGateEnvironment(ctx, tx, peek.ActorID, peek.ProjectID, peek.Host.ID); err != nil {
				return err
			}
			routeState, err := lockTurnGateReceipt(ctx, tx, peek, principal)
			if err != nil {
				return err
			}
			if routeState != "waiting_user" {
				continue
			}
			current, err := scanConversationTurnGate(tx.QueryRow(ctx, `SELECT `+turnGateColumns+` FROM conversation_turn_gates
WHERE id=$1 AND actor_id=$2 AND conversation_id=$3 AND message_id=$4 FOR SHARE`, peek.ID,
				principal.UserID, conversationID, messageID))
			if errors.Is(err, pgx.ErrNoRows) {
				continue
			}
			if err != nil {
				return err
			}
			if current.Status == "pending" {
				values = append(values, current)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return values, nil
}

// PendingConversationTurnGateQuestion is called before a completed main Turn
// is published. It holds the current route/session/privacy fence and only
// returns a question backed by the exact checkpoint page that issued it.
func (s *Store) PendingConversationTurnGateQuestion(ctx context.Context,
	claim app.ConversationRouteClaim) (string, bool, error) {
	identity := app.ConversationMainAgentIdentityForClaim(claim)
	if ctx == nil || app.ValidateConversationMainAgentIdentity(claim, identity) != nil || !claim.MainAgentToolsEnabled {
		return "", false, domain.InvalidArgument("turn_gate", "Turn request identity is invalid")
	}
	var question string
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := lockMainAgentCheckpointClaim(ctx, tx, claim); err != nil {
			return err
		}
		gate, err := scanConversationTurnGate(tx.QueryRow(ctx, `SELECT `+turnGateColumns+` FROM conversation_turn_gates
WHERE service_instance_id=$1::uuid AND owner_id=$2 AND actor_id=$3 AND conversation_id=$4 AND message_id=$5
 AND session_id=$6 AND kind='clarification' AND status='pending' ORDER BY version LIMIT 1 FOR SHARE`,
			identity.ServiceInstanceID, identity.OwnerID, identity.ActorID, identity.ConversationID, claim.Message.ID, identity.SessionID))
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if gate.ToolName != conversationTurnGateAskUserToolName || gate.Version < 1 || gate.CheckpointThrough < 0 ||
			gate.AuthorizationVersion != claim.Authorization.Version || len(gate.RequestDigest) != sha256.Size ||
			!validTurnGateQuestion(gate.Question) {
			return domain.NewError(domain.CodeConflict, "Turn clarification identity changed")
		}
		inputDigest, inputErr := turnGateDigest(claim.Input)
		authDigest, authErr := turnGateDigest(claim.Authorization)
		if inputErr != nil || authErr != nil || !bytes.Equal(inputDigest, gate.RouteInputDigest) || !bytes.Equal(authDigest, gate.AuthorizationDigest) {
			return domain.NewError(domain.CodeConflict, "Turn clarification authorization changed")
		}
		if err := requireConversationTurnGateCheckpointInHistory(ctx, tx, gate); err != nil {
			return err
		}
		question = gate.Question
		return nil
	})
	return question, question != "", err
}

// ListResolvedConversationTurnGates returns only answered clarification calls
// owned by the current resumed main-Agent route and durable DSH session.
func (s *Store) ListResolvedConversationTurnGates(ctx context.Context,
	claim app.ConversationRouteClaim) ([]app.ConversationTurnGate, error) {
	identity := app.ConversationMainAgentIdentityForClaim(claim)
	if ctx == nil || app.ValidateConversationMainAgentIdentity(claim, identity) != nil || !claim.MainAgentToolsEnabled {
		return nil, domain.InvalidArgument("turn_gate", "Turn resolution identity is invalid")
	}
	var values []app.ConversationTurnGate
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := lockMainAgentCheckpointClaim(ctx, tx, claim); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT `+turnGateColumns+` FROM conversation_turn_gates
WHERE service_instance_id=$1::uuid AND owner_id=$2 AND actor_id=$3 AND conversation_id=$4 AND message_id=$5
 AND session_id=$6 AND kind='clarification' AND status='answered' ORDER BY version LIMIT $7`,
			identity.ServiceInstanceID, identity.OwnerID, identity.ActorID, identity.ConversationID, claim.Message.ID,
			identity.SessionID, maxPendingConversationTurnGates+1)
		if err != nil {
			return fmt.Errorf("list resolved Turn requests: %w", err)
		}
		values = make([]app.ConversationTurnGate, 0, maxPendingConversationTurnGates)
		for rows.Next() {
			gate, err := scanConversationTurnGate(rows)
			if err != nil {
				rows.Close()
				return fmt.Errorf("read resolved Turn request: %w", err)
			}
			values = append(values, gate)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return fmt.Errorf("iterate resolved Turn requests: %w", err)
		}
		rows.Close()
		if len(values) > maxPendingConversationTurnGates {
			return domain.NewError(domain.CodeResultTooLarge, "too many resolved requests are attached to this message")
		}
		for _, gate := range values {
			if gate.ToolName != conversationTurnGateAskUserToolName || gate.Version < 1 || gate.CheckpointThrough < 0 ||
				gate.AuthorizationVersion != claim.Authorization.Version || len(gate.RequestDigest) != sha256.Size ||
				len(gate.ResponseCiphertext) == 0 || len(gate.ResponseDigest) != sha256.Size ||
				!validTurnGateQuestion(gate.Question) {
				return domain.NewError(domain.CodeConflict, "Turn clarification identity changed")
			}
			inputDigest, inputErr := turnGateDigest(claim.Input)
			authDigest, authErr := turnGateDigest(claim.Authorization)
			if inputErr != nil || authErr != nil || !bytes.Equal(inputDigest, gate.RouteInputDigest) ||
				!bytes.Equal(authDigest, gate.AuthorizationDigest) {
				return domain.NewError(domain.CodeConflict, "Turn clarification authorization changed")
			}
			if _, _, err := lockTurnGateEnvironment(ctx, tx, gate.ActorID, gate.ProjectID, ""); err != nil {
				return err
			}
			if err := requireConversationTurnGateCheckpointInHistory(ctx, tx, gate); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return values, nil
}

func requireConversationTurnGateCheckpointInHistory(ctx context.Context, tx pgx.Tx, gate app.ConversationTurnGate) error {
	var exists bool
	err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM conversation_main_agent_checkpoint_pages
WHERE service_instance_id=$1::uuid AND owner_id=$2 AND actor_id=$3 AND conversation_id=$4 AND session_id=$5
 AND through_sequence=$6 AND digest=$7)`, gate.ServiceInstanceID, gate.OwnerID, gate.ActorID, gate.ConversationID,
		gate.SessionID, gate.CheckpointThrough, gate.CheckpointDigest).Scan(&exists)
	if err != nil {
		return fmt.Errorf("verify Turn request checkpoint: %w", err)
	}
	if !exists {
		return domain.NewError(domain.CodeConflict, "original Turn checkpoint changed")
	}
	return nil
}

// lockTurnGateEnvironment follows project → execution gates → Host →
// conversation/route/session. It pins the actual Host/member grant instead
// of trusting the requested target or a model-supplied authorization value.
func lockTurnGateEnvironment(ctx context.Context, tx pgx.Tx, actorID, projectID, hostID string) (int64, app.ConversationTurnGateHost, error) {
	var target app.ConversationTurnGateHost
	var projectHostOwner string
	if projectID != "" {
		if _, _, err := lockProjectForActorInTx(ctx, tx, actorID, projectID, project.RoleMember, false); err != nil {
			return 0, target, err
		}
		if hostID != "" {
			err := tx.QueryRow(ctx, `SELECT resource_owner_id,version FROM project_resources
WHERE project_id=$1 AND kind='host' AND resource_id=$2 AND host_id=$2 AND active FOR SHARE`, projectID, hostID).
				Scan(&projectHostOwner, &target.ProjectResourceVersion)
			if err != nil || target.ProjectResourceVersion < 1 {
				return 0, target, domain.NewError(domain.CodeForbidden, "project Host authorization is unavailable")
			}
		}
	}
	if hostID != "" {
		if !domain.ValidHostID(hostID) {
			return 0, target, domain.InvalidArgument("turn_gate", "Host target is invalid")
		}
		if err := tx.QueryRow(ctx, `SELECT owner_id FROM hosts WHERE id=$1 AND deleted_at IS NULL`, hostID).Scan(&target.OwnerID); err != nil {
			return 0, target, domain.NewError(domain.CodeNotFound, "Host is unavailable")
		}
	}
	first, second := actorID, target.OwnerID
	if second == "" {
		second = first
	}
	if second < first {
		first, second = second, first
	}
	firstGate, err := requireOwnerExecutionEnabled(ctx, tx, first, nil)
	if err != nil {
		return 0, target, err
	}
	secondGate := firstGate
	if first != second {
		secondGate, err = requireOwnerExecutionEnabled(ctx, tx, second, nil)
		if err != nil {
			return 0, target, err
		}
	}
	actorEpoch := firstGate.epoch
	if actorID == second {
		actorEpoch = secondGate.epoch
	}
	if hostID == "" {
		return actorEpoch, target, nil
	}
	target.OwnerExecutionEpoch = firstGate.epoch
	if target.OwnerID == second {
		target.OwnerExecutionEpoch = secondGate.epoch
	}
	var lockedOwner, state, controlState string
	err = tx.QueryRow(ctx, `SELECT owner_id,state,control_state,runtime_generation,COALESCE(runtime_instance_id,''),control_version
FROM hosts WHERE id=$1 AND deleted_at IS NULL FOR SHARE`, hostID).
		Scan(&lockedOwner, &state, &controlState, &target.RuntimeGeneration, &target.RuntimeInstanceID, &target.ControlVersion)
	if err != nil || lockedOwner != target.OwnerID || state != "running" || controlState != "ai" ||
		target.RuntimeGeneration < 1 || target.RuntimeInstanceID == "" || target.ControlVersion < 0 ||
		(projectID != "" && projectHostOwner != target.OwnerID) {
		return 0, app.ConversationTurnGateHost{}, domain.NewError(domain.CodeConflict, "Host target or control has changed")
	}
	target.ID = hostID
	if target.OwnerID != actorID {
		err = tx.QueryRow(ctx, `SELECT grant_version::text FROM host_members WHERE host_id=$1 AND owner_id=$2 AND user_id=$3
 AND revoked_at IS NULL AND 'desktop:control'=ANY(permissions) FOR SHARE`, hostID, target.OwnerID, actorID).
			Scan(&target.MemberGrantVersion)
		if err != nil || target.MemberGrantVersion == "" {
			return 0, app.ConversationTurnGateHost{}, domain.NewError(domain.CodeForbidden, "Host control authorization is unavailable")
		}
	}
	return actorEpoch, target, nil
}

func lockPreparedTurnGateCall(ctx context.Context, tx pgx.Tx, call app.MainConversationToolCall) error {
	closed, err := lockMainAgentToolDispatch(ctx, tx, call)
	if err != nil {
		return err
	}
	if closed {
		return app.ErrMainAgentDispatchClosed
	}
	if call.Call.Name != "ask_user" {
		if err := requireConversationRouteScope(ctx, tx, call.Claim, identity.ScopeComputerOperate); err != nil {
			return err
		}
	}
	var modelID, toolName, state, dispatchOwner string
	var digest []byte
	var authorizationVersion, through, dispatchVersion int64
	err = tx.QueryRow(ctx, `SELECT t.model_call_id,t.tool_name,t.request_digest,t.state,t.authorization_version,t.checkpoint_through_sequence,
t.dispatch_lease_owner,t.dispatch_lease_version
FROM conversation_main_agent_tool_calls t
JOIN conversation_main_agent_issued_tool_calls i ON i.message_id=t.message_id AND i.session_id=t.session_id
 AND i.call_id=t.call_id AND i.actor_id=t.actor_id AND i.model_call_id=t.model_call_id
 AND i.tool_name=t.tool_name AND i.request_digest=t.request_digest
JOIN conversation_main_agent_model_calls m ON m.actor_id=i.actor_id AND m.call_id=i.model_call_id AND m.state='settled'
WHERE t.message_id=$1 AND t.session_id=$2 AND t.call_id=$3 AND t.actor_id=$4 FOR UPDATE OF t`,
		call.Claim.Message.ID, call.Identity.SessionID, call.Call.CallID, call.Identity.ActorID).
		Scan(&modelID, &toolName, &digest, &state, &authorizationVersion, &through, &dispatchOwner, &dispatchVersion)
	stateMatches := state == "prepared" && dispatchOwner == "" && dispatchVersion == 0 ||
		(state == "dispatched" || state == "unknown") && dispatchOwner == call.DispatchLeaseOwner &&
			dispatchVersion == call.DispatchLeaseVersion && call.DispatchLeaseOwner != "" && call.DispatchLeaseVersion > 0
	if err != nil || !stateMatches || modelID != call.ModelCallID || toolName != call.Call.Name ||
		!bytes.Equal(digest, call.RequestDigest) || authorizationVersion != call.Claim.Authorization.Version || through != call.ThroughSequence {
		return domain.NewError(domain.CodeConflict, "Turn tool call is not the exact prepared model request")
	}
	return nil
}

func currentTurnGateCheckpoint(ctx context.Context, tx pgx.Tx, instanceID, ownerID, actorID, conversationID, sessionID string,
	through int64) ([]byte, error) {
	var actualThrough int64
	var digest []byte
	err := tx.QueryRow(ctx, `SELECT through_sequence,digest FROM conversation_main_agent_checkpoint_heads
WHERE service_instance_id=$1::uuid AND owner_id=$2 AND actor_id=$3 AND conversation_id=$4 AND session_id=$5 FOR UPDATE`,
		instanceID, ownerID, actorID, conversationID, sessionID).Scan(&actualThrough, &digest)
	if err != nil || actualThrough != through || len(digest) != sha256.Size {
		return nil, domain.NewError(domain.CodeConflict, "original Turn checkpoint is no longer current")
	}
	return digest, nil
}

func (s *Store) CreateConversationTurnGate(ctx context.Context, command app.ConversationTurnGateCreate) (app.ConversationTurnGate, bool, error) {
	if ctx == nil {
		return app.ConversationTurnGate{}, false, domain.InvalidArgument("turn_gate", "context is required")
	}
	if err := app.ValidateConversationTurnGateCreate(command); err != nil {
		return app.ConversationTurnGate{}, false, err
	}
	call := command.Call
	var value app.ConversationTurnGate
	var replayed bool
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		hostID := ""
		if command.Kind == "approval" {
			hostID = call.Claim.Input.HostID
		}
		epoch, host, err := lockTurnGateEnvironment(ctx, tx, call.Identity.ActorID, call.Claim.Input.ProjectID, hostID)
		if err != nil {
			return err
		}
		if err := lockPreparedTurnGateCall(ctx, tx, call); err != nil {
			return err
		}
		checkpointDigest, err := currentTurnGateCheckpoint(ctx, tx, call.Identity.ServiceInstanceID, call.Identity.OwnerID,
			call.Identity.ActorID, call.Identity.ConversationID, call.Identity.SessionID, call.ThroughSequence)
		if err != nil {
			return err
		}
		authDigest, err := turnGateDigest(call.Claim.Authorization)
		if err != nil {
			return err
		}
		inputDigest, err := turnGateDigest(call.Claim.Input)
		if err != nil {
			return err
		}
		value, err = scanConversationTurnGate(tx.QueryRow(ctx, `SELECT `+turnGateColumns+` FROM conversation_turn_gates
WHERE message_id=$1 AND session_id=$2 AND call_id=$3 FOR UPDATE`, call.Claim.Message.ID, call.Identity.SessionID, call.Call.CallID))
		if err == nil {
			if value.ServiceInstanceID != call.Identity.ServiceInstanceID || value.OwnerID != call.Identity.OwnerID ||
				value.ActorID != call.Identity.ActorID || value.ConversationID != call.Identity.ConversationID ||
				value.ProjectID != call.Claim.Input.ProjectID || value.ModelCallID != call.ModelCallID || value.ToolName != call.Call.Name ||
				value.Kind != command.Kind || value.Question != command.Question || value.Approval != command.Approval ||
				value.AuthorizationVersion != call.Claim.Authorization.Version || value.ActorExecutionEpoch != epoch || value.Host != host ||
				value.CheckpointThrough != call.ThroughSequence || !bytes.Equal(value.RequestDigest, call.RequestDigest) ||
				!bytes.Equal(value.AuthorizationDigest, authDigest) || !bytes.Equal(value.RouteInputDigest, inputDigest) ||
				!bytes.Equal(value.CheckpointDigest, checkpointDigest) ||
				!turnGateTimesEqual(value.ExpiresAt, command.ExpiresAt) {
				return domain.NewError(domain.CodeConflict, "Turn request identity or authorization changed")
			}
			replayed = true
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		var version int64
		if err := tx.QueryRow(ctx, `SELECT COALESCE(max(version),0)+1 FROM conversation_turn_gates WHERE message_id=$1`,
			call.Claim.Message.ID).Scan(&version); err != nil {
			return fmt.Errorf("allocate Turn request version: %w", err)
		}
		approval := []byte(`{}`)
		if command.Kind == "approval" {
			approval, err = json.Marshal(command.Approval)
			if err != nil {
				return err
			}
		}
		value, err = scanConversationTurnGate(tx.QueryRow(ctx, `INSERT INTO conversation_turn_gates
(id,service_instance_id,owner_id,actor_id,conversation_id,project_id,message_id,session_id,call_id,model_call_id,tool_name,
request_digest,authorization_version,authorization_digest,route_input_digest,actor_execution_epoch,checkpoint_through_sequence,checkpoint_digest,
version,kind,status,question,approval,host_id,host_owner_id,host_owner_execution_epoch,host_runtime_generation,
host_runtime_instance_id,host_control_version,host_member_grant_version,project_host_resource_version,expires_at)
VALUES ($1,$2::uuid,$3,$4,$5,NULLIF($6,''),$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,'pending',$21,$22::jsonb,
NULLIF($23,''),NULLIF($24,''),NULLIF($25::bigint,0),NULLIF($26::bigint,0),NULLIF($27,''),CASE WHEN $23='' THEN NULL ELSE $28::bigint END,
NULLIF($29,'')::uuid,NULLIF($30,0),$31) RETURNING `+turnGateColumns,
			command.ID, call.Identity.ServiceInstanceID, call.Identity.OwnerID, call.Identity.ActorID, call.Identity.ConversationID,
			call.Claim.Input.ProjectID, call.Claim.Message.ID, call.Identity.SessionID, call.Call.CallID, call.ModelCallID,
			call.Call.Name, call.RequestDigest, call.Claim.Authorization.Version, authDigest, inputDigest, epoch, call.ThroughSequence,
			checkpointDigest, version, command.Kind, command.Question, approval, host.ID, host.OwnerID, host.OwnerExecutionEpoch,
			host.RuntimeGeneration, host.RuntimeInstanceID, host.ControlVersion, host.MemberGrantVersion, host.ProjectResourceVersion, command.ExpiresAt))
		if err != nil {
			return fmt.Errorf("create Turn user request: %w", err)
		}
		return nil
	})
	return value, replayed, err
}

// lockTurnGateReceipt does not require the original Worker lease: the user
// may reply after it is released. It still checks both credentials, project
// membership and the immutable accepted authorization/input snapshots.
func lockTurnGateReceipt(ctx context.Context, tx pgx.Tx, gate app.ConversationTurnGate,
	principal identity.Principal) (string, error) {
	if principal.UserID != gate.ActorID {
		return "", domain.NewError(domain.CodeNotFound, "Turn request not found")
	}
	receipt := app.ConversationMessageReceipt{ServiceInstanceID: gate.ServiceInstanceID,
		Message: conversation.Message{OwnerID: gate.OwnerID, ActorID: gate.ActorID, ConversationID: gate.ConversationID},
		Input:   app.ConversationRoutingInput{ProjectID: gate.ProjectID}}
	if err := lockConversationReceiptScopeInTx(ctx, tx, receipt); err != nil {
		return "", err
	}
	if err := authorizePersonalMutationInTx(ctx, tx, principal); err != nil {
		return "", err
	}
	var currentScopes []string
	if err := tx.QueryRow(ctx, `SELECT scopes FROM tokens WHERE id=$1 AND owner_id=$2 FOR SHARE`,
		principal.TokenID, principal.UserID).Scan(&currentScopes); err != nil {
		return "", domain.NewError(domain.CodeUnauthenticated, "response credential is unavailable")
	}
	current := identity.Principal{Kind: principal.Kind}
	for _, scope := range currentScopes {
		current.Scopes = append(current.Scopes, identity.Scope(scope))
	}
	if !current.HasScope(identity.ScopeTaskControl) {
		return "", domain.NewError(domain.CodeForbidden, "Turn response is not authorized")
	}
	var routeState string
	var metadata, authorization []byte
	err := tx.QueryRow(ctx, `SELECT state,request_metadata,authorization_snapshot FROM conversation_message_routes
WHERE service_instance_id=$1::uuid AND owner_id=$2 AND actor_id=$3 AND conversation_id=$4 AND message_id=$5
 AND execution_version=2 AND main_agent_tools_enabled AND NOT main_agent_dispatch_closed
	 AND state IN ('pending','processing','waiting_user','waiting_adjustment','routed','failed')
 AND cancel_requested_at IS NULL FOR UPDATE`,
		gate.ServiceInstanceID, gate.OwnerID, gate.ActorID, gate.ConversationID, gate.MessageID).Scan(&routeState, &metadata, &authorization)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", domain.NewError(domain.CodeConflict, "original Turn is no longer available")
	}
	if err != nil {
		return "", err
	}
	var input app.ConversationRoutingInput
	var original task.Authorization
	if json.Unmarshal(metadata, &input) != nil || json.Unmarshal(authorization, &original) != nil ||
		input.ProjectID != gate.ProjectID || original.Version != gate.AuthorizationVersion {
		return "", domain.NewError(domain.CodeConflict, "original Turn authorization changed")
	}
	inputDigest, inputErr := turnGateDigest(input)
	authDigest, authErr := turnGateDigest(original)
	if inputErr != nil || authErr != nil || !bytes.Equal(inputDigest, gate.RouteInputDigest) ||
		!bytes.Equal(authDigest, gate.AuthorizationDigest) || (gate.Kind == "approval" && input.HostID != gate.Host.ID) {
		return "", domain.NewError(domain.CodeConflict, "original Turn target or authorization changed")
	}
	if original.Kind != string(identity.KindSession) && original.Kind != string(identity.KindClient) {
		return "", domain.NewError(domain.CodeUnauthenticated, "original Turn credential is unavailable")
	}
	former := identity.Principal{UserID: gate.ActorID, Kind: identity.Kind(original.Kind), TokenID: original.TokenID,
		ClientInstallationID: original.ClientInstallationID}
	for _, scope := range original.Scopes {
		former.Scopes = append(former.Scopes, identity.Scope(scope))
	}
	if original.ExpiresAt == nil || !original.ExpiresAt.After(time.Now()) || !former.HasScope(identity.ScopeTaskSubmit) ||
		(gate.Kind == "approval" && !former.HasScope(identity.ScopeComputerOperate)) {
		return "", domain.NewError(domain.CodeUnauthenticated, "original Turn credential is unavailable")
	}
	if err := authorizePersonalMutationInTx(ctx, tx, former); err != nil {
		return "", err
	}
	if err := tx.QueryRow(ctx, `SELECT scopes FROM tokens WHERE id=$1 AND owner_id=$2 FOR SHARE`,
		former.TokenID, gate.ActorID).Scan(&currentScopes); err != nil {
		return "", domain.NewError(domain.CodeUnauthenticated, "original Turn credential is unavailable")
	}
	current = identity.Principal{Kind: former.Kind}
	for _, scope := range currentScopes {
		current.Scopes = append(current.Scopes, identity.Scope(scope))
	}
	if !current.HasScope(identity.ScopeTaskSubmit) || (gate.Kind == "approval" && !current.HasScope(identity.ScopeComputerOperate)) {
		return "", domain.NewError(domain.CodeForbidden, "original Turn authorization is unavailable")
	}
	blocked, err := conversationPrivacyContextBlockedInTx(ctx, tx, app.ConversationRouteClaim{
		ServiceInstanceID: gate.ServiceInstanceID, Message: receipt.Message})
	if err != nil {
		return "", err
	}
	if blocked {
		return "", domain.NewError(domain.CodeConflict, "conversation requires a new privacy context")
	}
	if err := requireConversationTurnGateCheckpointInHistory(ctx, tx, gate); err != nil {
		return "", err
	}
	return routeState, nil
}

func (s *Store) RespondConversationTurnGate(ctx context.Context, response app.StoredConversationTurnGateResponse) (app.ConversationTurnGate, bool, error) {
	if ctx == nil {
		return app.ConversationTurnGate{}, false, domain.InvalidArgument("turn_gate", "context is required")
	}
	if err := app.ValidateStoredConversationTurnGateResponse(response, s.operationResultSealer.Load()); err != nil {
		return app.ConversationTurnGate{}, false, err
	}
	var result app.ConversationTurnGate
	var replayed, expired bool
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		peek, err := scanConversationTurnGate(tx.QueryRow(ctx, `SELECT `+turnGateColumns+` FROM conversation_turn_gates
WHERE id=$1 AND actor_id=$2 AND conversation_id=$3 AND message_id=$4`, response.GateID, response.Principal.UserID,
			response.ConversationID, response.MessageID))
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeNotFound, "Turn request not found")
		}
		if err != nil {
			return err
		}
		epoch, host, err := lockTurnGateEnvironment(ctx, tx, peek.ActorID, peek.ProjectID, peek.Host.ID)
		if err != nil {
			return err
		}
		if epoch != peek.ActorExecutionEpoch || host != peek.Host {
			return domain.NewError(domain.CodeConflict, "Turn target or authorization changed")
		}
		routeState, err := lockTurnGateReceipt(ctx, tx, peek, response.Principal)
		if err != nil {
			return err
		}
		result, err = scanConversationTurnGate(tx.QueryRow(ctx, `SELECT `+turnGateColumns+` FROM conversation_turn_gates
WHERE id=$1 AND actor_id=$2 AND conversation_id=$3 AND message_id=$4 FOR UPDATE`, response.GateID,
			response.Principal.UserID, response.ConversationID, response.MessageID))
		if err != nil || result.Version != response.Version || result.Host != host || result.ActorExecutionEpoch != epoch {
			return domain.NewError(domain.CodeConflict, "Turn request version or target changed")
		}
		if _, found, err := findIdempotency(ctx, tx, response.Idempotency); err != nil {
			return err
		} else if found {
			if result.Status == "pending" {
				return domain.NewError(domain.CodeIdempotencyConflict, "idempotency key was recorded without resolving the Turn request")
			}
			replayed = true
			return nil
		}
		if result.Status != "pending" {
			return domain.NewError(domain.CodeConflict, "Turn request was already answered")
		}
		if routeState != "waiting_user" && result.Kind != "approval" {
			return domain.NewError(domain.CodeConflict, "original Turn is not waiting for this answer")
		}
		if err := tx.QueryRow(ctx, `SELECT expires_at IS NOT NULL AND expires_at<=clock_timestamp()
FROM conversation_turn_gates WHERE id=$1`, result.ID).Scan(&expired); err != nil {
			return err
		}
		if expired {
			if result.Kind == "approval" {
				_, err = tx.Exec(ctx, `UPDATE conversation_turn_gates SET status='expired',responded_at=clock_timestamp() WHERE id=$1`, result.ID)
			}
			return err
		}
		status := "answered"
		if result.Kind == "clarification" && (response.Decision != "" || len(response.Ciphertext) == 0) {
			return domain.InvalidArgument("turn_gate", "clarification requires an answer")
		}
		if result.Kind == "approval" {
			if len(response.Ciphertext) != 0 || (response.Decision != task.PendingDecisionApprove && response.Decision != task.PendingDecisionReject) {
				return domain.InvalidArgument("turn_gate", "approval requires an explicit decision")
			}
			status = "approved"
			if response.Decision == task.PendingDecisionReject {
				status = "rejected"
			}
		}
		result, err = scanConversationTurnGate(tx.QueryRow(ctx, `UPDATE conversation_turn_gates
SET status=$2,response_ciphertext=$3,response_digest=$4,responded_at=clock_timestamp()
WHERE id=$1 AND status='pending' RETURNING `+turnGateColumns, result.ID, status, response.Ciphertext, response.Digest))
		if err != nil {
			return fmt.Errorf("resolve Turn request: %w", err)
		}
		tag, err := tx.Exec(ctx, `INSERT INTO idempotency_keys(owner_id,operation,key,request_hash,resource_id,related_id)
VALUES ($1,$2,$3,$4,$5,$6) ON CONFLICT DO NOTHING`, response.Idempotency.OwnerID, response.Idempotency.Operation,
			response.Idempotency.Key, response.Idempotency.RequestHash, response.Idempotency.ResourceID, response.Idempotency.RelatedID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return domain.NewError(domain.CodeIdempotencyConflict, "idempotency key was used for another Turn response")
		}
		if result.Kind == "clarification" {
			updated, err := tx.Exec(ctx, `UPDATE conversation_message_routes SET state='pending',route_attempt=route_attempt+1,
auto_retry_count=0,available_after=clock_timestamp(),failure_reason='',updated_at=clock_timestamp()
WHERE service_instance_id=$1::uuid AND owner_id=$2 AND actor_id=$3 AND conversation_id=$4 AND message_id=$5
 AND state='waiting_user' AND lease_owner='' AND lease_expires_at IS NULL AND main_agent_tools_enabled
 AND route_attempt<9223372036854775807`, result.ServiceInstanceID, result.OwnerID, result.ActorID, result.ConversationID, result.MessageID)
			if err != nil {
				return fmt.Errorf("resume main Agent Turn after clarification: %w", err)
			}
			if updated.RowsAffected() != 1 {
				return domain.NewError(domain.CodeConflict, "original Turn could not be resumed")
			}
			messageUpdate, err := tx.Exec(ctx, `UPDATE conversation_messages SET delivery_status='pending'
WHERE id=$1 AND owner_id=$2 AND actor_id=$3 AND conversation_id=$4 AND role='user' AND task_id IS NULL
 AND delivery_status IN ('pending','applied')`, result.MessageID, result.OwnerID, result.ActorID, result.ConversationID)
			if err != nil || messageUpdate.RowsAffected() != 1 {
				return domain.NewError(domain.CodeConflict, "original Turn message could not be resumed")
			}
			if err := syncConversationDuplicateMessages(ctx, tx, result.MessageID); err != nil {
				return err
			}
			var mutationID string
			if err := tx.QueryRow(ctx, `SELECT client_message_id FROM conversation_messages WHERE id=$1`, result.MessageID).Scan(&mutationID); err != nil {
				return err
			}
			if err := recordAccountObjectChanges(ctx, tx, accountObjectChange{OwnerID: result.OwnerID,
				ObjectType: "message", ObjectID: result.MessageID, Operation: "upsert", MutationID: mutationID}); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil && expired {
		return app.ConversationTurnGate{}, false, domain.NewError(domain.CodeConflict, "Turn request expired")
	}
	return result, replayed, err
}

func (s *Store) ReadResolvedConversationTurnGate(ctx context.Context, call app.MainConversationToolCall) (app.ConversationTurnGate, error) {
	if ctx == nil || !validMainAgentToolCall(call) || !app.ValidDSHModelToolCallID(call.ModelCallID) {
		return app.ConversationTurnGate{}, domain.InvalidArgument("turn_gate", "Turn tool identity is invalid")
	}
	digest, err := app.MainConversationToolRequestDigest(call.Call)
	if err != nil || !bytes.Equal(digest, call.RequestDigest) {
		return app.ConversationTurnGate{}, domain.NewError(domain.CodeConflict, "Turn tool request changed")
	}
	var result app.ConversationTurnGate
	err = s.WithTx(ctx, func(tx pgx.Tx) error {
		peek, err := scanConversationTurnGate(tx.QueryRow(ctx, `SELECT `+turnGateColumns+` FROM conversation_turn_gates
WHERE message_id=$1 AND session_id=$2 AND call_id=$3 AND actor_id=$4`, call.Claim.Message.ID, call.Identity.SessionID,
			call.Call.CallID, call.Identity.ActorID))
		if err != nil {
			return domain.NewError(domain.CodeNotFound, "Turn request not found")
		}
		epoch, host, err := lockTurnGateEnvironment(ctx, tx, call.Identity.ActorID, call.Claim.Input.ProjectID, peek.Host.ID)
		if err != nil {
			return err
		}
		if err := lockPreparedTurnGateCall(ctx, tx, call); err != nil {
			return err
		}
		checkpointDigest, err := currentTurnGateCheckpoint(ctx, tx, call.Identity.ServiceInstanceID, call.Identity.OwnerID,
			call.Identity.ActorID, call.Identity.ConversationID, call.Identity.SessionID, call.ThroughSequence)
		if err != nil {
			return err
		}
		result, err = scanConversationTurnGate(tx.QueryRow(ctx, `SELECT `+turnGateColumns+` FROM conversation_turn_gates
WHERE id=$1 FOR UPDATE`, peek.ID))
		if err != nil {
			return err
		}
		authDigest, authErr := turnGateDigest(call.Claim.Authorization)
		inputDigest, inputErr := turnGateDigest(call.Claim.Input)
		if authErr != nil || inputErr != nil || result.ServiceInstanceID != call.Identity.ServiceInstanceID ||
			result.OwnerID != call.Identity.OwnerID || result.ActorID != call.Identity.ActorID ||
			result.ConversationID != call.Identity.ConversationID || result.ProjectID != call.Claim.Input.ProjectID ||
			result.ModelCallID != call.ModelCallID || result.ToolName != call.Call.Name ||
			result.AuthorizationVersion != call.Claim.Authorization.Version || result.ActorExecutionEpoch != epoch || result.Host != host ||
			result.CheckpointThrough != call.ThroughSequence || !bytes.Equal(result.RequestDigest, call.RequestDigest) ||
			!bytes.Equal(result.AuthorizationDigest, authDigest) || !bytes.Equal(result.RouteInputDigest, inputDigest) ||
			!bytes.Equal(result.CheckpointDigest, checkpointDigest) ||
			(result.Status != "answered" && result.Status != "approved" && result.Status != "rejected") {
			return domain.NewError(domain.CodeConflict, "Turn request is unresolved or its authorization changed")
		}
		return nil
	})
	return result, err
}
