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
	"morde/server/internal/domain/project"
	"morde/server/internal/domain/task"
)

type conversationTaskHandoffWrite struct {
	SessionID                 string
	CallID                    string
	SnapshotID                string
	CandidateDigest           []byte
	CheckpointThroughSequence int64
	TaskID                    string
}

func conversationTaskHandoffForTurnInTx(ctx context.Context, tx pgx.Tx, claim app.ConversationRouteClaim) (string, error) {
	var taskID string
	err := tx.QueryRow(ctx, `SELECT task_id FROM conversation_task_handoffs
WHERE message_id=$1 AND owner_id=$2 AND actor_id=$3 AND conversation_id=$4 AND session_id=$5`,
		claim.Message.ID, claim.Message.OwnerID, claim.Message.ActorID, claim.Message.ConversationID,
		app.ConversationMainAgentIdentityForClaim(claim).SessionID).Scan(&taskID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read conversation Task handoff: %w", err)
	}
	return taskID, nil
}

// persistConversationTaskHandoffInTx runs only after the new Task has been
// inserted. The same transaction closes Turn dispatch and records the Task's
// source call, so a Worker cannot observe a queued Task without its fence.
func persistConversationTaskHandoffInTx(ctx context.Context, tx pgx.Tx, claim app.ConversationRouteClaim,
	taskID string, handoff *conversationTaskHandoffWrite) error {
	if handoff == nil || !domain.ValidTaskID(taskID) || len(handoff.CandidateDigest) != 32 {
		return domain.InvalidArgument("task_handoff", "Task handoff identity is invalid")
	}
	result, err := tx.Exec(ctx, `UPDATE conversation_message_routes SET main_agent_dispatch_closed=true,updated_at=clock_timestamp()
WHERE message_id=$1 AND service_instance_id=$2::uuid AND owner_id=$3 AND actor_id=$4 AND conversation_id=$5
 AND state='processing' AND lease_owner=$6 AND lease_version=$7 AND lease_expires_at>clock_timestamp()
 AND execution_version=2 AND main_agent_tools_enabled AND NOT main_agent_dispatch_closed`,
		claim.Message.ID, claim.ServiceInstanceID, claim.Message.OwnerID, claim.Message.ActorID,
		claim.Message.ConversationID, claim.LeaseOwner, claim.LeaseVersion)
	if err != nil {
		return fmt.Errorf("close main Agent dispatch for Task handoff: %w", err)
	}
	if result.RowsAffected() != 1 {
		return domain.NewError(domain.CodeConflict, "main Agent dispatch is no longer available for handoff")
	}
	if _, err := tx.Exec(ctx, `INSERT INTO conversation_task_handoffs
(message_id,owner_id,actor_id,conversation_id,session_id,call_id,task_id,candidate_snapshot_id,
 candidate_snapshot_digest,task_revision,authorization_version,checkpoint_through_sequence)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,0,$10,$11)`, claim.Message.ID, claim.Message.OwnerID,
		claim.Message.ActorID, claim.Message.ConversationID, handoff.SessionID, handoff.CallID, taskID,
		handoff.SnapshotID, handoff.CandidateDigest, claim.Authorization.Version, handoff.CheckpointThroughSequence); err != nil {
		return fmt.Errorf("persist conversation Task handoff: %w", err)
	}
	return nil
}

func recoverConversationTaskHandoffInTx(ctx context.Context, tx pgx.Tx, command app.ConversationTaskHandoffCommand,
	requestDigest []byte) (app.ConversationTaskHandoffResult, bool, error) {
	claim := command.Claim
	sessionID := app.ConversationMainAgentIdentityForClaim(claim).SessionID
	var taskID, snapshotID, toolName string
	var storedDigest []byte
	var authorizationVersion int64
	err := tx.QueryRow(ctx, `SELECT handoff.task_id,handoff.candidate_snapshot_id,call.tool_name,
call.request_digest,handoff.authorization_version
FROM conversation_task_handoffs handoff
JOIN conversation_main_agent_tool_calls call ON call.message_id=handoff.message_id
 AND call.session_id=handoff.session_id AND call.call_id=handoff.call_id
WHERE handoff.message_id=$1 AND handoff.owner_id=$2 AND handoff.actor_id=$3
 AND handoff.conversation_id=$4 AND handoff.session_id=$5 AND handoff.call_id=$6
FOR UPDATE OF handoff,call`, claim.Message.ID, claim.Message.OwnerID, claim.Message.ActorID,
		claim.Message.ConversationID, sessionID, command.Call.CallID).
		Scan(&taskID, &snapshotID, &toolName, &storedDigest, &authorizationVersion)
	if errors.Is(err, pgx.ErrNoRows) {
		return app.ConversationTaskHandoffResult{}, false, nil
	}
	if err != nil {
		return app.ConversationTaskHandoffResult{}, false, fmt.Errorf("read committed Task handoff: %w", err)
	}
	if toolName != app.MainConversationCreateTaskToolName || snapshotID != command.SnapshotID ||
		authorizationVersion != claim.Authorization.Version || !bytes.Equal(storedDigest, requestDigest) {
		return app.ConversationTaskHandoffResult{}, false, domain.NewError(domain.CodeIdempotencyConflict, "Task handoff call was used differently")
	}
	return app.ConversationTaskHandoffResult{TaskID: taskID, Status: "waiting"}, true, nil
}

func (s *Store) RecoverConversationTaskHandoff(ctx context.Context, command app.ConversationTaskHandoffCommand) (app.ConversationTaskHandoffResult, bool, error) {
	parsed, err := app.ParseMainConversationCreateTaskCommand(command.Claim, command.Call)
	if err != nil {
		return app.ConversationTaskHandoffResult{}, false, err
	}
	digest, err := app.MainConversationToolRequestDigest(parsed.Call)
	if err != nil {
		return app.ConversationTaskHandoffResult{}, false, err
	}
	var result app.ConversationTaskHandoffResult
	var found bool
	err = s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := lockMainAgentCheckpointClaim(ctx, tx, parsed.Claim); err != nil {
			return err
		}
		if err := requireConversationRouteScope(ctx, tx, parsed.Claim, identity.ScopeTaskSubmit); err != nil {
			return err
		}
		var err error
		result, found, err = recoverConversationTaskHandoffInTx(ctx, tx, parsed, digest)
		return err
	})
	return result, found, err
}

func (s *Store) CreateConversationTaskHandoff(ctx context.Context, command app.ConversationTaskHandoffCommand) (app.ConversationTaskHandoffResult, error) {
	parsed, err := app.ParseMainConversationCreateTaskCommand(command.Claim, command.Call)
	if err != nil {
		return app.ConversationTaskHandoffResult{}, err
	}
	digest, err := app.MainConversationToolRequestDigest(parsed.Call)
	if err != nil {
		return app.ConversationTaskHandoffResult{}, err
	}
	claim := parsed.Claim
	var result app.ConversationTaskHandoffResult
	err = s.WithTx(ctx, func(tx pgx.Tx) error {
		// Follow normal Task submission lock order: project resources and the
		// execution gate precede Hosts, Workspace, conversation and Task rows.
		if claim.Input.ProjectID != "" {
			if _, _, err := lockProjectForActorInTx(ctx, tx, claim.Message.ActorID, claim.Input.ProjectID, project.RoleMember, false); err != nil {
				return err
			}
		}
		needsWorkspace := parsed.FileDeliveryIntent == task.FileDeliveryRequired ||
			parsed.FileDeliveryIntent == task.FileDeliveryUnclear && claim.Input.WorkspaceID != "" &&
				(claim.Input.WorkspaceInputRevision != nil || len(claim.Input.WorkspaceContextDigest) != 0)
		if needsWorkspace && claim.Input.ProjectID != "" && claim.Input.WorkspaceID != "" {
			if _, _, err := lockProjectTaskWorkspaceAccess(ctx, tx, claim.Input.ProjectID,
				claim.Message.ActorID, claim.Input.WorkspaceID, false); err != nil {
				return err
			}
		}
		if _, err := requireOwnerExecutionEnabled(ctx, tx, claim.Message.ActorID, nil); err != nil {
			return err
		}
		lockedHosts, err := lockConversationTaskCandidateHostsInTx(ctx, tx, claim)
		if err != nil {
			return err
		}
		if needsWorkspace {
			if _, _, err := validateConversationRouteWorkspaceInputSnapshot(ctx, tx, claim); err != nil {
				return err
			}
		}
		if err := lockMainAgentCheckpointClaim(ctx, tx, claim); err != nil {
			return err
		}
		if err := requireConversationRouteScope(ctx, tx, claim, identity.ScopeTaskRead); err != nil {
			return err
		}
		if err := requireConversationRouteScope(ctx, tx, claim, identity.ScopeTaskSubmit); err != nil {
			return err
		}
		if existing, found, err := recoverConversationTaskHandoffInTx(ctx, tx, parsed, digest); err != nil {
			return err
		} else if found {
			result = existing
			return nil
		}
		identityValue := app.ConversationMainAgentIdentityForClaim(claim)
		var state, toolName, leaseOwner, modelID string
		var through, authorizationVersion, leaseVersion int64
		var storedDigest []byte
		err = tx.QueryRow(ctx, `SELECT call.state,call.tool_name,call.request_digest,call.checkpoint_through_sequence,
call.authorization_version,call.dispatch_lease_owner,call.dispatch_lease_version,model.model_id
FROM conversation_main_agent_tool_calls call
JOIN conversation_main_agent_model_calls model ON model.actor_id=call.actor_id AND model.call_id=call.model_call_id
WHERE call.message_id=$1 AND call.session_id=$2 AND call.call_id=$3 AND call.owner_id=$4
 AND call.actor_id=$5 AND call.conversation_id=$6 AND call.service_instance_id=$7::uuid
 AND model.message_id=call.message_id AND model.session_id=call.session_id AND model.state='settled'
FOR UPDATE OF call`, claim.Message.ID, identityValue.SessionID, parsed.Call.CallID, claim.Message.OwnerID,
			claim.Message.ActorID, claim.Message.ConversationID, claim.ServiceInstanceID).
			Scan(&state, &toolName, &storedDigest, &through, &authorizationVersion, &leaseOwner, &leaseVersion, &modelID)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeConflict, "authorized Task creation call is unavailable")
		}
		if err != nil {
			return fmt.Errorf("lock Task creation tool call: %w", err)
		}
		if state != "dispatched" || toolName != app.MainConversationCreateTaskToolName ||
			!bytes.Equal(storedDigest, digest) || authorizationVersion != claim.Authorization.Version ||
			leaseOwner != claim.LeaseOwner || leaseVersion != claim.LeaseVersion {
			return domain.NewError(domain.CodeConflict, "Task creation call is no longer current")
		}
		candidateResult, err := s.mainConversationToolResultInTx(ctx, tx, claim, parsed.CandidateCallID, app.CloudDSHMainConversationTasksToolName)
		if err != nil {
			return err
		}
		if !app.MainConversationTaskToolResultSnapshot(candidateResult, parsed.SnapshotID, parsed.CandidateCallID) {
			return domain.NewError(domain.CodeConflict, "complete Task candidates were not confirmed")
		}
		if err := validateConversationTaskCandidateSnapshotInTx(ctx, tx, claim, parsed.SnapshotID); err != nil {
			return err
		}
		if err := requireConversationTaskCandidateHostsInTx(ctx, tx, claim, lockedHosts); err != nil {
			return err
		}
		candidates, candidateDigest, incomplete, err := loadLiveConversationTaskCandidatesInTx(ctx, tx, claim, true)
		if err != nil {
			return err
		}
		if incomplete && len(parsed.DependencyTaskIDs) != 0 {
			// The complete, checkpointed page chain has already been checked.
			// Resolve selected dependencies outside the first bounded page while
			// retaining the same conversation and Task row locks.
			rows, err := tx.Query(ctx, `SELECT t.id,t.status,t.desired_revision FROM tasks t
WHERE t.owner_id=$1 AND t.initiator_id=$2 AND t.conversation_id=$3
 AND t.project_id IS NOT DISTINCT FROM NULLIF($4,'') AND t.id=ANY($5::text[])
 AND NOT EXISTS (SELECT 1 FROM conversation_route_internal_tool_calls hidden WHERE hidden.task_id=t.id)
ORDER BY t.id`, claim.Message.OwnerID, claim.Message.ActorID, claim.Message.ConversationID,
				claim.Input.ProjectID, parsed.DependencyTaskIDs)
			if err != nil {
				return fmt.Errorf("read Task handoff dependencies: %w", err)
			}
			for rows.Next() {
				var candidate app.ConversationRouteCandidate
				var status string
				if err := rows.Scan(&candidate.TaskID, &status, &candidate.Revision); err != nil {
					rows.Close()
					return fmt.Errorf("scan Task handoff dependency: %w", err)
				}
				candidate.InitiatorID, candidate.Status = claim.Message.ActorID, task.Status(status)
				candidates = append(candidates, candidate)
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return fmt.Errorf("iterate Task handoff dependencies: %w", err)
			}
		}
		if !app.ValidConversationRouteDependencyIDs(parsed.DependencyTaskIDs, candidates) {
			return domain.NewError(domain.CodeConflict, "Task dependencies or candidates changed")
		}
		current, err := loadConversationRouteSnapshotInTx(ctx, tx, claim, true, s.operationResultSealer.Load())
		if err != nil {
			return err
		}
		if current.ResultReviewSuperseded || current.AggregationUnresolved || current.PreviousMissing || current.PreviousCycle {
			return domain.NewError(domain.CodeConflict, "conversation context must be resolved before creating a Task")
		}
		write := &conversationTaskHandoffWrite{SessionID: identityValue.SessionID, CallID: parsed.Call.CallID,
			SnapshotID: parsed.SnapshotID, CandidateDigest: candidateDigest, CheckpointThroughSequence: through}
		if err := createConversationRouteTask(ctx, tx, claim, parsed.Objective, modelID, parsed.DependencyTaskIDs,
			parsed.FileDeliveryIntent, candidates, current.Summary, task.AgentToolProfile(""), parsed.Title, parsed.DoneWhen,
			nil, "", write, s.operationResultSealer.Load()); err != nil {
			return err
		}
		result = app.ConversationTaskHandoffResult{TaskID: write.TaskID, Status: "waiting"}
		return nil
	})
	return result, err
}

var _ app.ConversationTaskHandoffStore = (*Store)(nil)
