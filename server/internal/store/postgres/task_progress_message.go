package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"
	"morde/server/internal/domain/task"
)

func (s *Store) CommitTaskProgressMessage(ctx context.Context, request app.TaskProgressMessageCommit) (app.TaskProgressMessageResult, error) {
	if err := validateTaskProgressMessageCommit(request); err != nil {
		return app.TaskProgressMessageResult{}, err
	}
	factRefs := canonicalTaskProgressFactReferences(request.FactRefs)
	refIDs := make([]string, len(factRefs))
	for i := range factRefs {
		refIDs[i] = factRefs[i].RecordID
	}
	refsJSON, err := json.Marshal(refIDs)
	if err != nil {
		return app.TaskProgressMessageResult{}, domain.NewError(domain.CodeInternal, "Task progress references could not be encoded")
	}
	sourceDigest := sha256.Sum256(refsJSON)
	summaryDigest := sha256.Sum256([]byte(request.Summary))
	operationKey := app.AgentOperationKey(request.CallID)
	var result app.TaskProgressMessageResult
	err = s.WithTx(ctx, func(tx pgx.Tx) error {
		fence := request.Fence
		agentFence := app.AgentInstanceFence{TaskID: fence.TaskID, OwnerID: fence.OwnerID, InitiatorID: fence.InitiatorID,
			AgentInstanceID: fence.AgentInstanceID, AgentGeneration: fence.AgentGeneration, AgentSessionID: fence.AgentSessionID,
			LeaseOwner: fence.LeaseOwner, LeaseVersion: fence.LeaseVersion, AuthorizationVersion: fence.AuthorizationVersion,
			EngineVersion: fence.EngineVersion, ProfileVersion: fence.ProfileVersion}
		// ModelTaskFence intentionally has no SupervisorID. Validate its bound
		// fields in validateTaskProgressMessageCommit, then recheck persisted
		// Agent identity, lease, authorization and session inside this transaction.
		current, err := lockAuthorizedAgentTask(ctx, tx, agentFence)
		if err != nil {
			return err
		}
		if current.InstanceID != fence.AgentInstanceID || current.Generation != fence.AgentGeneration ||
			current.SessionID != fence.AgentRootSessionID || fence.AgentSessionID != fence.AgentRootSessionID ||
			current.InitiatorID != fence.InitiatorID || current.EngineVersion != fence.EngineVersion ||
			current.ProfileVersion != fence.ProfileVersion {
			return domain.NewError(domain.CodeUnauthenticated, "Task progress root Agent fence changed")
		}
		if err := lockActiveAgentLease(ctx, tx, agentFence); err != nil {
			return err
		}
		var taskRevision, desiredRevision, authorizationVersion int64
		var taskStatus, executionLocation, conversationID, agentSessionID string
		var agentGeneration int64
		var usageToolCalls, budgetToolCalls int64
		if err := tx.QueryRow(ctx, `SELECT current_revision,desired_revision,auth_version,status,execution_location,conversation_id,
agent_session_id,agent_generation,usage_tool_calls,budget_tool_calls
FROM tasks WHERE id=$1 AND owner_id=$2 AND initiator_id=$3 FOR UPDATE`, fence.TaskID, fence.OwnerID, fence.InitiatorID).
			Scan(&taskRevision, &desiredRevision, &authorizationVersion, &taskStatus, &executionLocation, &conversationID,
				&agentSessionID, &agentGeneration, &usageToolCalls, &budgetToolCalls); errors.Is(err, pgx.ErrNoRows) {
			return missingTaskError()
		} else if err != nil {
			return fmt.Errorf("lock Task for progress message: %w", err)
		}
		if taskRevision != fence.TaskRevision || desiredRevision != fence.TaskRevision || authorizationVersion != fence.AuthorizationVersion ||
			taskStatus != string(task.StatusRunning) || executionLocation != "server" || agentSessionID != fence.AgentRootSessionID ||
			agentGeneration != fence.AgentGeneration || conversationID == "" {
			return domain.NewError(domain.CodeConflict, "Task revision or root Agent changed before progress was saved")
		}
		var parentSessionID string
		var sessionRevision int64
		if err := tx.QueryRow(ctx, `SELECT COALESCE(parent_session_id,''),task_revision FROM task_agent_sessions
WHERE task_id=$1 AND owner_id=$2 AND session_id=$3 FOR UPDATE`, fence.TaskID, fence.OwnerID, fence.AgentRootSessionID).
			Scan(&parentSessionID, &sessionRevision); errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeUnauthenticated, "Task root Agent session is unavailable")
		} else if err != nil {
			return fmt.Errorf("lock Task root Agent session: %w", err)
		}
		if parentSessionID != "" || sessionRevision != fence.TaskRevision {
			return domain.NewError(domain.CodeUnauthenticated, "Task progress must be published by the current root Agent session")
		}
		var admitted bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (
SELECT 1 FROM task_agent_tool_call_admissions admission
WHERE admission.task_id=$1 AND admission.owner_id=$2 AND admission.operation_key=$3
  AND admission.agent_instance_id=$4 AND admission.agent_generation=$5
  AND admission.root_session_id=$6 AND admission.call_session_id=$6
  AND admission.through_sequence=$7
)`, fence.TaskID, fence.OwnerID, operationKey, fence.AgentInstanceID, fence.AgentGeneration,
			fence.AgentRootSessionID, fence.ThroughSequence).Scan(&admitted); err != nil {
			return fmt.Errorf("verify admitted Task progress call: %w", err)
		}
		if !admitted {
			return domain.NewError(domain.CodeUnauthenticated, "Task progress call was not admitted")
		}
		var callSuperseded bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM task_agent_tool_supersessions
WHERE task_id=$1 AND owner_id=$2 AND operation_key=$3)`, fence.TaskID, fence.OwnerID, operationKey).Scan(&callSuperseded); err != nil {
			return fmt.Errorf("check superseded Task progress call: %w", err)
		}
		if callSuperseded {
			return domain.NewError(domain.CodeConflict, "a newer user instruction superseded this progress update")
		}
		appliedSteers, err := appliedTaskAgentSteersAfterCheckpoint(ctx, tx, fence, fence.AgentRootSessionID, current.CheckpointThrough)
		if err != nil {
			return err
		}
		if len(appliedSteers) > 0 {
			return domain.NewError(domain.CodeConflict, "a newer user instruction superseded this progress update")
		}
		var reusedCallID bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM task_steps WHERE task_id=$1 AND agent_session_id=$2 AND tool_call_key=$3)`,
			fence.TaskID, fence.AgentRootSessionID, request.CallID).Scan(&reusedCallID); err != nil {
			return fmt.Errorf("check Task progress call identity reuse: %w", err)
		}
		if reusedCallID {
			return domain.NewError(domain.CodeIdempotencyConflict, "Task progress call identity was already used by another tool")
		}
		var pendingSteer bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (
SELECT 1 FROM conversation_messages
WHERE task_id=$1 AND owner_id=$2 AND actor_id=$3 AND conversation_id=$4 AND role='user'
  AND source_kind<>'task_result_review' AND delivery_status='pending' AND delivery_mode='steer'
)`, fence.TaskID, fence.OwnerID, fence.InitiatorID, conversationID).Scan(&pendingSteer); err != nil {
			return fmt.Errorf("check pending Task steer before progress message: %w", err)
		}
		if pendingSteer {
			return domain.NewError(domain.CodeConflict, "a newer user instruction is waiting; Task progress was not published")
		}

		var priorSourceDigest, priorSummaryDigest []byte
		var priorMessageID string
		err = tx.QueryRow(ctx, `SELECT source_set_sha256,summary_sha256,message_id FROM task_progress_message_receipts
WHERE task_id=$1 AND task_revision=$2 AND root_session_id=$3 AND tool_call_id=$4 FOR UPDATE`,
			fence.TaskID, fence.TaskRevision, fence.AgentRootSessionID, request.CallID).
			Scan(&priorSourceDigest, &priorSummaryDigest, &priorMessageID)
		if err == nil {
			if !bytes.Equal(priorSourceDigest, sourceDigest[:]) || !bytes.Equal(priorSummaryDigest, summaryDigest[:]) {
				return idempotencyConflict()
			}
			result = app.TaskProgressMessageResult{MessageID: priorMessageID, Replayed: true}
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("read Task progress call receipt: %w", err)
		}

		var existingMessageID string
		var existingSummaryDigest []byte
		err = tx.QueryRow(ctx, `SELECT message_id,summary_sha256 FROM task_progress_message_source_sets
WHERE task_id=$1 AND task_revision=$2 AND source_set_sha256=$3 FOR UPDATE`,
			fence.TaskID, fence.TaskRevision, sourceDigest[:]).Scan(&existingMessageID, &existingSummaryDigest)
		if err == nil {
			if !bytes.Equal(existingSummaryDigest, summaryDigest[:]) {
				return idempotencyConflict()
			}
			if err := incrementTaskProgressMessageUsage(ctx, tx, fence.TaskID, usageToolCalls, budgetToolCalls); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO task_progress_message_receipts
(task_id,task_revision,root_session_id,tool_call_id,source_set_sha256,summary_sha256,message_id)
VALUES($1,$2,$3,$4,$5,$6,$7)`, fence.TaskID, fence.TaskRevision, fence.AgentRootSessionID, request.CallID,
				sourceDigest[:], summaryDigest[:], existingMessageID); err != nil {
				return fmt.Errorf("record duplicate Task progress call: %w", err)
			}
			result = app.TaskProgressMessageResult{MessageID: existingMessageID, Replayed: true}
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("read Task progress source receipt: %w", err)
		}

		if err := validateTaskProgressSourceReferences(ctx, tx, fence, factRefs); err != nil {
			return err
		}
		if usageToolCalls >= budgetToolCalls {
			return domain.NewError(domain.CodeQuotaExceeded, "Task tool-call budget is exhausted")
		}
		messageID, err := domain.NewMessageID()
		if err != nil {
			return fmt.Errorf("create Task progress message identity: %w", err)
		}
		identity := taskAssistantOutputIdentity(taskAssistantOutputKindMessage, fence.OwnerID, fence.TaskID,
			conversationID, messageID, "", fence.TaskRevision)
		protected, err := s.sealTaskAssistantOutput(identity, request.Summary)
		if err != nil {
			return fmt.Errorf("protect Task progress message: %w", err)
		}
		if err := s.saveTaskAssistantOutput(ctx, tx, identity, protected); err != nil {
			return err
		}
		if err := insertMessage(ctx, tx, conversation.Message{ID: messageID, ConversationID: conversationID,
			OwnerID: fence.OwnerID, ActorID: fence.InitiatorID, Role: conversation.RoleAssistant,
			MessageKind: conversation.MessageKindTaskProgress, Content: protected.Projection, TaskID: fence.TaskID,
			SourceKind: "task", DeliveryStatus: conversation.DeliveryApplied}); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO task_progress_message_source_sets
(task_id,owner_id,task_revision,source_set_sha256,summary_sha256,fact_refs,message_id)
VALUES($1,$2,$3,$4,$5,$6,$7)`, fence.TaskID, fence.OwnerID, fence.TaskRevision, sourceDigest[:], summaryDigest[:], refIDs, messageID); err != nil {
			return fmt.Errorf("record Task progress sources: %w", err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO task_progress_message_receipts
(task_id,task_revision,root_session_id,tool_call_id,source_set_sha256,summary_sha256,message_id)
VALUES($1,$2,$3,$4,$5,$6,$7)`, fence.TaskID, fence.TaskRevision, fence.AgentRootSessionID, request.CallID,
			sourceDigest[:], summaryDigest[:], messageID); err != nil {
			return fmt.Errorf("record Task progress call receipt: %w", err)
		}
		if err := incrementTaskProgressMessageUsage(ctx, tx, fence.TaskID, usageToolCalls, budgetToolCalls); err != nil {
			return err
		}
		sequence, err := incrementTaskEventSequence(ctx, tx, fence.TaskID)
		if err != nil {
			return err
		}
		payload, err := json.Marshal(map[string]any{"message_id": messageID,
			"message_kind": string(conversation.MessageKindTaskProgress), "task_revision": fence.TaskRevision})
		if err != nil {
			return fmt.Errorf("encode Task progress notification: %w", err)
		}
		if err := insertTaskProgressMessageEvent(ctx, tx, task.Event{TaskID: fence.TaskID, Sequence: sequence,
			Type: "task.message", Payload: payload}, fence.TaskRevision); err != nil {
			return err
		}
		if err := recordAccountObjectChanges(ctx, tx, accountObjectChange{OwnerID: fence.OwnerID,
			ObjectType: "message", ObjectID: messageID, Operation: "upsert"}); err != nil {
			return err
		}
		result = app.TaskProgressMessageResult{MessageID: messageID}
		return nil
	})
	return result, err
}

func validateTaskProgressMessageCommit(request app.TaskProgressMessageCommit) error {
	fence := request.Fence
	if !domain.ValidTaskID(fence.TaskID) || !domain.ValidUserID(fence.OwnerID) || !domain.ValidUserID(fence.InitiatorID) ||
		!agentToolAdmissionIdentifier(fence.AgentSessionID) || fence.AgentSessionID != fence.AgentRootSessionID ||
		!agentToolAdmissionIdentifier(fence.AgentRootSessionID) || !agentToolAdmissionIdentifier(fence.AgentInstanceID) ||
		fence.AgentGeneration < 1 || fence.TaskRevision < 0 || fence.LeaseOwner == "" || fence.LeaseVersion < 1 ||
		fence.AuthorizationVersion < 1 || fence.ThroughSequence < 0 || fence.EngineVersion == "" || fence.ProfileVersion == "" ||
		!app.ValidDSHModelToolCallID(request.CallID) || !utf8.ValidString(request.Summary) ||
		strings.TrimSpace(request.Summary) != request.Summary || utf8.RuneCountInString(request.Summary) < 1 ||
		utf8.RuneCountInString(request.Summary) > 200 || strings.ContainsFunc(request.Summary, unicode.IsControl) ||
		len(request.FactRefs) < 1 || len(request.FactRefs) > 3 {
		return domain.InvalidArgument("task_progress", "Task progress message fields are invalid")
	}
	for _, ref := range request.FactRefs {
		if !domain.ValidTaskID(ref.TaskID) || ref.TaskID != fence.TaskID || !agentToolAdmissionIdentifier(ref.AgentSessionID) ||
			ref.EventSequence < 1 || !domain.ValidStepID(ref.StepID) || !app.ValidDSHModelToolCallID(ref.CallID) ||
			ref.TaskRevision != fence.TaskRevision || len(ref.RecordID) == 0 || len(ref.RecordID) > 2048 ||
			!utf8.ValidString(ref.RecordID) || strings.ContainsRune(ref.RecordID, '\x00') {
			return domain.InvalidArgument("task_progress.fact_refs", "Task progress source reference is invalid")
		}
	}
	return nil
}

func canonicalTaskProgressFactReferences(values []app.TaskProgressMessageFactReference) []app.TaskProgressMessageFactReference {
	result := append([]app.TaskProgressMessageFactReference(nil), values...)
	sort.Slice(result, func(i, j int) bool { return result[i].RecordID < result[j].RecordID })
	unique := result[:0]
	for _, value := range result {
		if len(unique) == 0 || unique[len(unique)-1].RecordID != value.RecordID {
			unique = append(unique, value)
		}
	}
	return unique
}

func incrementTaskProgressMessageUsage(ctx context.Context, tx pgx.Tx, taskID string, expected, budget int64) error {
	if expected < 0 || budget < 1 || expected >= budget {
		return domain.NewError(domain.CodeQuotaExceeded, "Task tool-call budget is exhausted")
	}
	tag, err := tx.Exec(ctx, `UPDATE tasks SET usage_tool_calls=usage_tool_calls+1,updated_at=clock_timestamp()
WHERE id=$1 AND usage_tool_calls=$2 AND budget_tool_calls=$3 AND usage_tool_calls<budget_tool_calls`, taskID, expected, budget)
	if err != nil {
		return fmt.Errorf("charge Task progress tool call: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return domain.NewError(domain.CodeConflict, "Task tool-call budget changed before progress was saved")
	}
	return nil
}

func validateTaskProgressSourceReferences(ctx context.Context, tx pgx.Tx, fence app.ModelTaskFence,
	refs []app.TaskProgressMessageFactReference) error {
	for _, ref := range refs {
		var valid bool
		err := tx.QueryRow(ctx, `SELECT EXISTS (
SELECT 1
FROM task_events event
JOIN task_steps step ON step.task_id=event.task_id AND step.id=$5
JOIN task_agent_sessions agent ON agent.task_id=step.task_id AND agent.owner_id=$2 AND agent.session_id=step.agent_session_id
JOIN task_step_details detail ON detail.task_id=step.task_id AND detail.owner_id=$2 AND detail.step_id=step.id
WHERE event.task_id=$1 AND event.sequence=$6 AND event.event_type IN ('task.step','task.step_waiting_user','task.waiting_user')
  AND event.payload->>'step_id'=step.id
  AND event.payload->>'sequence'=step.sequence::text
  AND event.payload->>'kind'='tool'
  AND event.payload->>'status'=step.status
  AND step.task_revision=$3 AND step.agent_session_id=$4 AND step.tool_call_key=$7
  AND step.status IN ('succeeded','failed') AND step.detail_state='available'
  AND detail.task_revision=$3 AND agent.task_revision=$3
)`, fence.TaskID, fence.OwnerID, fence.TaskRevision, ref.AgentSessionID, ref.StepID, ref.EventSequence, ref.CallID).
			Scan(&valid)
		if err != nil {
			return fmt.Errorf("revalidate Task progress source: %w", err)
		}
		if !valid {
			return domain.NewError(domain.CodeForbidden, "a cited fact is no longer a readable result from this Task revision")
		}
	}
	return nil
}

func insertTaskProgressMessageEvent(ctx context.Context, tx pgx.Tx, event task.Event, revision int64) error {
	if !domain.ValidTaskID(event.TaskID) || event.Sequence < 1 || event.Type != "task.message" || revision < 0 {
		return domain.InvalidArgument("event", "Task progress event fields are invalid")
	}
	payload, err := eventPayload(event)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO task_events (task_id,sequence,event_type,payload,task_revision)
VALUES ($1,$2,'task.message',$3,$4)`, event.TaskID, event.Sequence, payload, revision)
	if err != nil {
		return fmt.Errorf("insert Task progress message event: %w", err)
	}
	return nil
}

var _ app.TaskProgressMessageStore = (*Store)(nil)
