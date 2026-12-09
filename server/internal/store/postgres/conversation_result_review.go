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
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
)

type conversationReviewSource struct {
	app.ConversationTaskResultSource
	TurnID        string
	UserMessageID string
	PayloadSHA256 []byte
}

type conversationReviewSourceIdentity struct {
	TaskID       string
	TaskRevision int64
}

// enqueueConversationResultReviewInTx turns a durable Task result batch into a
// hidden route event. The existing route worker and DSH coordinator own reply generation.
func (s *Store) enqueueConversationResultReviewInTx(ctx context.Context, tx pgx.Tx, messageID string) (bool, error) {
	var batch conversationResultBatch
	var state, triggerMessageID string
	err := tx.QueryRow(ctx, `SELECT b.message_id,b.service_instance_id::text,b.owner_id,b.actor_id,b.conversation_id,
COALESCE(c.project_id,''),b.authorization_version,b.state,COALESCE(b.trigger_message_id,'')
FROM conversation_result_batches b JOIN conversations c ON c.id=b.conversation_id AND c.owner_id=b.owner_id
WHERE b.message_id=$1 FOR UPDATE OF b`, messageID).Scan(&batch.MessageID, &batch.ServiceInstanceID,
		&batch.OwnerID, &batch.ActorID, &batch.ConversationID, &batch.ProjectID, &batch.AuthorizationVersion, &state, &triggerMessageID)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && (state != "pending" || triggerMessageID != "") {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("lock conversation result review batch: %w", err)
	}
	rows, err := tx.Query(ctx, `SELECT user_message_id,task_id,task_revision,event_sequence,turn_id,content,payload_sha256,authorization_version
FROM conversation_result_sources WHERE batch_message_id=$1 AND state='pending' ORDER BY source_order FOR UPDATE`, batch.MessageID)
	if err != nil {
		return false, fmt.Errorf("lock conversation result review sources: %w", err)
	}
	sources := make([]conversationReviewSource, 0)
	for rows.Next() {
		var source conversationReviewSource
		if err := rows.Scan(&source.UserMessageID, &source.TaskID, &source.TaskRevision, &source.EventSequence,
			&source.TurnID, &source.Content, &source.PayloadSHA256, &source.AuthorizationVersion); err != nil {
			rows.Close()
			return false, fmt.Errorf("read conversation result review source: %w", err)
		}
		sources = append(sources, source)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return false, fmt.Errorf("iterate conversation result review sources: %w", err)
	}
	if len(sources) == 0 || len(sources) > maxConversationResultSources {
		return false, domain.NewError(domain.CodeInvalidState, "conversation result review sources are unavailable")
	}
	requestSources := make([]app.ConversationTaskResultSource, 0, len(sources))
	var inputBytes int
	for _, source := range sources {
		var currentRevision, desiredRevision, authVersion int64
		var status, result, turnID, objective string
		var dependenciesSatisfied bool
		err := tx.QueryRow(ctx, `SELECT current_revision,desired_revision,auth_version,status,result,
	COALESCE(current_step,''),objective,NOT EXISTS (SELECT 1 FROM task_dependencies dependency JOIN tasks prerequisite
  ON prerequisite.id=dependency.dependency_task_id AND prerequisite.owner_id=dependency.owner_id
    AND prerequisite.conversation_id=dependency.conversation_id
  WHERE dependency.task_id=tasks.id AND (prerequisite.initiator_id<>tasks.initiator_id OR prerequisite.project_id IS DISTINCT FROM tasks.project_id
    OR prerequisite.status<>'completed'
    OR prerequisite.current_revision<>dependency.required_revision OR prerequisite.desired_revision<>dependency.required_revision))
FROM tasks WHERE id=$1 AND owner_id=$2 AND initiator_id=$3 AND conversation_id=$4 FOR UPDATE`,
			source.TaskID, batch.OwnerID, batch.ActorID, batch.ConversationID).Scan(
			&currentRevision, &desiredRevision, &authVersion, &status, &result, &turnID, &objective, &dependenciesSatisfied)
		if err != nil {
			return false, fmt.Errorf("lock conversation result review task: %w", err)
		}
		if currentRevision != source.TaskRevision || desiredRevision != source.TaskRevision || status != string(task.StatusCompleted) ||
			result != source.Content || turnID != source.TurnID || authVersion != source.AuthorizationVersion ||
			batch.AuthorizationVersion != source.AuthorizationVersion || !dependenciesSatisfied || len(source.PayloadSHA256) != sha256.Size {
			if _, err := tx.Exec(ctx, `UPDATE conversation_result_sources SET state='superseded'
WHERE task_id=$1 AND task_revision=$2 AND state='pending'`, source.TaskID, source.TaskRevision); err != nil {
				return false, fmt.Errorf("supersede stale conversation result review source: %w", err)
			}
			continue
		}
		identity := taskAssistantOutputIdentity(taskAssistantOutputKindResult, batch.OwnerID, source.TaskID,
			batch.ConversationID, "", source.TurnID, source.TaskRevision)
		exact, found, err := s.readTaskAssistantOutput(ctx, tx, identity, source.Content)
		if err != nil {
			return false, fmt.Errorf("read protected conversation result review source: %w", err)
		}
		digest := sha256.Sum256([]byte(exact))
		if !found || !bytes.Equal(source.PayloadSHA256, digest[:]) {
			return false, domain.NewError(domain.CodeInvalidState, "conversation result review source is unavailable")
		}
		source.Content = exact
		inputBytes += len(objective) + len(source.Content)
		if inputBytes > app.MaxAssistantMessageBytes {
			if _, err := tx.Exec(ctx, `UPDATE conversation_result_batches SET state='failed',updated_at=clock_timestamp()
WHERE message_id=$1 AND state='pending'`, batch.MessageID); err != nil {
				return false, fmt.Errorf("fail oversized conversation result review: %w", err)
			}
			return false, nil
		}
		source.Objective = objective
		requestSources = append(requestSources, source.ConversationTaskResultSource)
	}
	if len(requestSources) == 0 {
		if _, err := tx.Exec(ctx, `UPDATE conversation_result_batches SET state='superseded',updated_at=clock_timestamp()
WHERE message_id=$1 AND state='pending'`, batch.MessageID); err != nil {
			return false, fmt.Errorf("finish superseded conversation result review: %w", err)
		}
		return false, nil
	}
	triggerID, err := domain.NewMessageID()
	if err != nil {
		return false, err
	}
	clientMessageID := "task-result-" + strings.TrimPrefix(batch.MessageID, "m")
	input := app.ConversationRoutingInput{ProjectID: batch.ProjectID, ResultReviewID: batch.MessageID}
	authorization := task.Authorization{Kind: string(identity.KindSession), Scopes: []string{string(identity.ScopeTaskSubmit)},
		Version: batch.AuthorizationVersion}
	metadata, err := json.Marshal(input)
	if err != nil {
		return false, fmt.Errorf("encode task result review route: %w", err)
	}
	authorizationJSON, err := json.Marshal(authorization)
	if err != nil {
		return false, fmt.Errorf("encode task result review authorization: %w", err)
	}
	requestHash, err := json.Marshal(struct {
		MessageID string                             `json:"message_id"`
		Sources   []app.ConversationTaskResultSource `json:"sources"`
	}{batch.MessageID, requestSources})
	if err != nil {
		return false, fmt.Errorf("encode task result review identity: %w", err)
	}
	requestDigest := sha256.Sum256(requestHash)
	trigger := conversation.Message{ID: triggerID, OwnerID: batch.OwnerID, ActorID: batch.ActorID,
		ConversationID: batch.ConversationID, Role: conversation.RoleUser,
		Content: "Completed Task results are ready for review.", SourceKind: "task_result_review", DeliveryStatus: conversation.DeliveryPending}
	if err := insertMessage(ctx, tx, trigger); err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO conversation_message_routes
(service_instance_id,owner_id,actor_id,conversation_id,message_id,client_message_id,request_hash,request_metadata,authorization_snapshot,execution_version)
VALUES ($1::uuid,$2,$3,$4,$5,$6,$7,$8::jsonb,$9::jsonb,$10)`, batch.ServiceInstanceID, batch.OwnerID, batch.ActorID,
		batch.ConversationID, triggerID, clientMessageID, requestDigest[:], string(metadata), string(authorizationJSON), app.ConversationRouteExecutionVersionMainAgent); err != nil {
		return false, fmt.Errorf("persist task result review route: %w", err)
	}
	result, err := tx.Exec(ctx, `UPDATE conversation_result_batches SET state='processing',trigger_message_id=$2,updated_at=clock_timestamp()
WHERE message_id=$1 AND state='pending' AND trigger_message_id IS NULL`, batch.MessageID, triggerID)
	if err != nil {
		return false, fmt.Errorf("queue conversation result review: %w", err)
	}
	if result.RowsAffected() != 1 {
		return false, domain.NewError(domain.CodeConflict, "conversation result review changed while queuing")
	}
	return true, nil
}

func loadConversationTaskResultReviewInTx(ctx context.Context, tx pgx.Tx, claim app.ConversationRouteClaim, sealer *app.Sealer) (*app.ConversationTaskResultReview, error) {
	if _, err := tx.Exec(ctx, `UPDATE conversation_result_sources source SET state='superseded'
FROM task_outcome_publication_slots slot
WHERE source.batch_message_id=$1 AND source.owner_id=$2 AND source.conversation_id=$3 AND source.actor_id=$4
  AND source.state='pending' AND slot.task_id=source.task_id AND slot.owner_id=source.owner_id
  AND slot.task_revision=source.task_revision AND slot.publication_kind='final' AND slot.source_key<>source.batch_message_id`,
		claim.Input.ResultReviewID, claim.Message.OwnerID, claim.Message.ConversationID, claim.Message.ActorID); err != nil {
		return nil, fmt.Errorf("supersede already published task result review sources: %w", err)
	}
	rows, err := tx.Query(ctx, `SELECT batch.retry_attempt,source.user_message_id,source.task_id,source.task_revision,source.event_sequence,
source.authorization_version,source.turn_id,source.content,source.payload_sha256,source.content_protected,task.result,task.objective,task.current_revision,
task.desired_revision,task.status,COALESCE(task.current_step,''),task.auth_version,
COALESCE(output.state,''),COALESCE(output.turn_id,''),COALESCE(output.output_ciphertext,''::bytea),COALESCE(output.output_sha256,''::bytea),COALESCE(output.projection_sha256,''::bytea),
NOT EXISTS (SELECT 1 FROM task_dependencies dependency JOIN tasks prerequisite
  ON prerequisite.id=dependency.dependency_task_id AND prerequisite.owner_id=dependency.owner_id
    AND prerequisite.conversation_id=dependency.conversation_id
  WHERE dependency.task_id=task.id AND (prerequisite.initiator_id<>task.initiator_id OR prerequisite.project_id IS DISTINCT FROM task.project_id
    OR prerequisite.status<>'completed'
    OR prerequisite.current_revision<>dependency.required_revision OR prerequisite.desired_revision<>dependency.required_revision))
FROM conversation_result_batches batch JOIN conversation_result_sources source ON source.batch_message_id=batch.message_id
JOIN tasks task ON task.id=source.task_id AND task.owner_id=source.owner_id AND task.conversation_id=source.conversation_id
LEFT JOIN task_assistant_output_records output ON output.task_id=source.task_id AND output.owner_id=source.owner_id
 AND output.conversation_id=source.conversation_id AND output.output_kind='task_result' AND output.object_id=''
 AND output.task_revision=source.task_revision
WHERE batch.message_id=$1 AND batch.trigger_message_id=$2 AND batch.state='processing' AND source.state='pending'
 AND NOT EXISTS (SELECT 1 FROM task_outcome_publication_slots slot WHERE slot.task_id=source.task_id
   AND slot.owner_id=source.owner_id AND slot.task_revision=source.task_revision
   AND slot.publication_kind='final' AND slot.source_key<>source.batch_message_id)
ORDER BY source.source_order FOR SHARE OF batch,source,task`, claim.Input.ResultReviewID, claim.Message.ID)
	if err != nil {
		return nil, fmt.Errorf("load task result review sources: %w", err)
	}
	value := &app.ConversationTaskResultReview{Sources: make([]app.ConversationTaskResultSource, 0)}
	stale := false
	for rows.Next() {
		var source app.ConversationTaskResultSource
		var userMessageID, turnID, status, currentStep, sourceProjection, resultProjection, outputState, outputTurnID string
		var payloadDigest, outputCiphertext, outputDigest, outputProjectionDigest []byte
		var currentRevision, desiredRevision, authVersion int64
		var sourceProtected, dependenciesSatisfied bool
		if err := rows.Scan(&value.RetryAttempt, &userMessageID, &source.TaskID, &source.TaskRevision, &source.EventSequence,
			&source.AuthorizationVersion, &turnID, &sourceProjection, &payloadDigest, &sourceProtected, &resultProjection, &source.Objective,
			&currentRevision, &desiredRevision, &status, &currentStep, &authVersion, &outputState, &outputTurnID,
			&outputCiphertext, &outputDigest, &outputProjectionDigest, &dependenciesSatisfied); err != nil {
			rows.Close()
			return nil, fmt.Errorf("read task result review source: %w", err)
		}
		if resultProjection != sourceProjection {
			stale = true
			continue
		}
		resultIdentity := taskAssistantOutputIdentity(taskAssistantOutputKindResult, claim.Message.OwnerID, source.TaskID,
			claim.Message.ConversationID, "", turnID, source.TaskRevision)
		source.Content = sourceProjection
		found := sourceProtected && outputState == taskAssistantOutputStateSealed && outputTurnID == turnID && sealer != nil
		if found {
			exact, openErr := app.OpenTaskAssistantOutput(sealer, resultIdentity, app.TaskAssistantOutputRecord{
				Projection: resultProjection, Ciphertext: outputCiphertext, SHA256: outputDigest,
				ProjectionSHA256: outputProjectionDigest,
			})
			if openErr != nil {
				rows.Close()
				return nil, fmt.Errorf("open protected task result review source: %w", openErr)
			}
			source.Content = exact
		}
		digest := sha256.Sum256([]byte(source.Content))
		found = found && bytes.Equal(outputDigest, digest[:])
		if !domain.ValidMessageID(userMessageID) || !domain.ValidStepID(turnID) || currentRevision != source.TaskRevision ||
			desiredRevision != source.TaskRevision || status != string(task.StatusCompleted) || !found ||
			currentStep != turnID || authVersion != source.AuthorizationVersion || source.AuthorizationVersion != claim.Authorization.Version ||
			!dependenciesSatisfied || !bytes.Equal(payloadDigest, digest[:]) {
			stale = true
			continue
		}
		value.Sources = append(value.Sources, source)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, fmt.Errorf("iterate task result review sources: %w", err)
	}
	if stale || len(value.Sources) == 0 {
		if err := supersedeConversationTaskResultReviewInTx(ctx, tx, claim); err != nil {
			return nil, err
		}
		return nil, nil
	}
	if len(value.Sources) == 0 || len(value.Sources) > maxConversationResultSources {
		return nil, domain.NewError(domain.CodeConflict, "task result review source is unavailable")
	}
	return value, nil
}

func supersedeConversationTaskResultReviewInTx(ctx context.Context, tx pgx.Tx, claim app.ConversationRouteClaim) error {
	taskIDs, err := conversationResultReviewTaskIDsInTx(ctx, tx, claim.Input.ResultReviewID)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE conversation_result_sources SET state='superseded'
WHERE batch_message_id=$1 AND state='pending'`, claim.Input.ResultReviewID); err != nil {
		return fmt.Errorf("supersede stale task result review sources: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE conversation_result_batches SET state='superseded',updated_at=clock_timestamp()
WHERE message_id=$1 AND state='processing'`, claim.Input.ResultReviewID); err != nil {
		return fmt.Errorf("supersede stale task result review batch: %w", err)
	}
	changes := make([]accountObjectChange, 0, len(taskIDs)+1)
	for _, taskID := range taskIDs {
		changes = append(changes, accountObjectChange{OwnerID: claim.Message.OwnerID, ObjectType: "task", ObjectID: taskID, Operation: "upsert"})
	}
	changes = append(changes, accountObjectChange{OwnerID: claim.Message.OwnerID, ObjectType: "conversation",
		ObjectID: claim.Message.ConversationID, Operation: "upsert"})
	return recordAccountObjectChanges(ctx, tx, changes...)
}

func conversationResultReviewTaskIDsInTx(ctx context.Context, tx pgx.Tx, batchMessageID string) ([]string, error) {
	rows, err := tx.Query(ctx, `SELECT DISTINCT task_id FROM conversation_result_sources WHERE batch_message_id=$1 ORDER BY task_id`, batchMessageID)
	if err != nil {
		return nil, fmt.Errorf("list task result review sources: %w", err)
	}
	defer rows.Close()
	var taskIDs []string
	for rows.Next() {
		var taskID string
		if err := rows.Scan(&taskID); err != nil {
			return nil, fmt.Errorf("read task result review source: %w", err)
		}
		taskIDs = append(taskIDs, taskID)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate task result review sources: %w", err)
	}
	return taskIDs, nil
}

func lockTaskResultReviewRouteClaim(ctx context.Context, tx pgx.Tx, claim app.ConversationRouteClaim, sourceKind string) error {
	if sourceKind != "task_result_review" || !domain.ValidMessageID(claim.Input.ResultReviewID) ||
		claim.Authorization.Kind != string(identity.KindSession) || claim.Authorization.Version < 1 ||
		len(claim.Authorization.Scopes) != 1 || claim.Authorization.Scopes[0] != string(identity.ScopeTaskSubmit) {
		return domain.NewError(domain.CodeConflict, "task result review route identity is invalid")
	}
	var valid bool
	err := tx.QueryRow(ctx, `SELECT batch.service_instance_id=$1::uuid AND batch.owner_id=$2 AND batch.actor_id=$3
AND batch.conversation_id=$4 AND batch.authorization_version=$5 AND batch.state='processing'
AND batch.trigger_message_id=$6 AND message.source_kind='task_result_review'
AND message.role='user' AND message.content='Completed Task results are ready for review.'
FROM conversation_result_batches batch JOIN conversation_messages message ON message.id=batch.trigger_message_id
WHERE batch.message_id=$7 FOR SHARE OF batch,message`, claim.ServiceInstanceID, claim.Message.OwnerID, claim.Message.ActorID,
		claim.Message.ConversationID, claim.Authorization.Version, claim.Message.ID, claim.Input.ResultReviewID).Scan(&valid)
	if err != nil || !valid {
		return domain.NewError(domain.CodeConflict, "task result review route is no longer current")
	}
	return nil
}

func conversationTaskResultValidationStateInTx(ctx context.Context, tx pgx.Tx, ownerID string, source app.ConversationTaskResultSource) (app.TaskValidationState, error) {
	pending := app.TaskValidationPending
	digest := sha256.Sum256([]byte(source.Content))
	var locked bool
	err := tx.QueryRow(ctx, `SELECT true
FROM task_validation_reviews review
JOIN tasks task ON task.id=review.task_id AND task.owner_id=review.owner_id
JOIN task_events event ON event.task_id=review.task_id AND event.sequence=review.result_event_sequence
WHERE review.task_id=$1 AND review.owner_id=$2 AND review.task_revision=$3
  AND review.result_event_sequence=$4 AND review.result_sha256=$5
  AND review.state='reviewed' AND task.status='completed'
  AND task.current_revision=review.task_revision AND task.desired_revision=review.task_revision
  AND task.result=$6 AND sha256(convert_to(task.result,'UTF8'))=review.result_sha256
  AND event.task_revision=review.task_revision AND event.event_type='task.result'
  AND event.result_content_sha256=review.result_sha256
  AND task_validation_artifact_evidence_current(review.task_id,review.owner_id,review.artifact_content_evidence)
FOR SHARE OF review,task,event`, source.TaskID, ownerID, source.TaskRevision, source.EventSequence, digest[:], source.Content).Scan(&locked)
	if errors.Is(err, pgx.ErrNoRows) {
		return pending, nil
	}
	if err != nil {
		return pending, fmt.Errorf("lock Task validation facts for result receipt: %w", err)
	}
	state, current, err := currentTaskValidationVerdictInTx(ctx, tx, source.TaskID, ownerID,
		source.TaskRevision, source.EventSequence, digest[:])
	if err != nil {
		return pending, fmt.Errorf("read current Task validation verdict for result receipt: %w", err)
	}
	if !current {
		return pending, nil
	}
	authorized, err := lockTaskValidationAuthorizationCurrentInTx(ctx, tx, source.TaskID, ownerID)
	if err != nil {
		return pending, fmt.Errorf("verify Task authorization before result receipt: %w", err)
	}
	if !authorized {
		return pending, nil
	}
	if !app.ValidTaskValidationState(state) {
		return pending, nil
	}
	return state, nil
}

func conversationTaskResultReceipt(reply string, sources []app.ConversationTaskResultSource, states []app.TaskValidationState) string {
	return conversationTaskResultReceiptWithDeliveryFacts(reply, sources, states, nil)
}

func conversationResultIndependentReviewPendingInTx(ctx context.Context, tx pgx.Tx, ownerID string, source app.ConversationTaskResultSource) (bool, error) {
	digest := sha256.Sum256([]byte(source.Content))
	var pending bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (
SELECT 1 FROM task_validation_reviews
WHERE task_id=$1 AND owner_id=$2 AND task_revision=$3 AND result_event_sequence=$4 AND result_sha256=$5
 AND (state='processing' OR (state='pending' AND execution_model_call_id IS NOT NULL)))`,
		source.TaskID, ownerID, source.TaskRevision, source.EventSequence, digest[:]).Scan(&pending)
	if err != nil {
		return false, fmt.Errorf("read pending independent validation for result receipt: %w", err)
	}
	return pending, nil
}

// Chat gets the reviewed answer and short notices from authoritative facts.
// The source mapping, precise revisions and operation/check records remain in
// their existing Task detail and audit stores, not in the assistant message.
func conversationTaskResultReceiptWithDeliveryFacts(reply string, sources []app.ConversationTaskResultSource,
	states []app.TaskValidationState, deliveryFacts []conversationResultDeliveryFacts) string {
	var failed, hasNotes, reviewPending bool
	for index := range sources {
		state := app.TaskValidationPending
		if index < len(states) && app.ValidTaskValidationState(states[index]) {
			state = states[index]
		}
		failed = failed || state == app.TaskValidationFail
		hasNotes = hasNotes || state == app.TaskValidationPassNotes
		reviewPending = reviewPending || (state == app.TaskValidationPending && index < len(deliveryFacts) &&
			deliveryFacts[index].independentReviewPending)
	}

	var notices []string
	switch {
	case failed:
		notices = append(notices, "有结果未通过核验，请查看任务详情。")
	case hasNotes:
		notices = append(notices, "结果已核验，有注意事项，请查看任务详情。")
	}
	if reviewPending {
		notices = append(notices, "有结果尚未完成核验，请查看任务详情。")
	}

	var unresolved, unsuccessful, approvedWithoutReceipt, approvedSuccess, deniedApproval, artifacts, coverageGap, checksFailed bool
	passedChecks, finalSnapshotGap := 0, false
	for _, facts := range deliveryFacts {
		unresolved = unresolved || facts.pendingOperations > 0 || facts.unknownOperations > 0
		unsuccessful = unsuccessful || facts.nonSuccessOperations > 0
		artifacts = artifacts || facts.hasArtifacts
		replay := facts.validationReplay
		coverageGap = coverageGap || (facts.validationPlan != nil && (replay == nil ||
			replay.State == app.TaskValidationReplayPending || !replay.RequirementSetVerified || !replay.FinalWorkspaceSnapshotVerified))
		checksFailed = checksFailed || (replay != nil && replay.State == app.TaskValidationReplayFail)
		if replay != nil {
			for _, check := range replay.Checks {
				if check.Status == app.TaskValidationReplayPass && check.ActualCoverageVerified && check.RequirementSourceVerified {
					passedChecks++
					finalSnapshotGap = finalSnapshotGap || !replay.FinalWorkspaceSnapshotVerified
				}
			}
		}
		for _, approval := range facts.approvals {
			deniedApproval = deniedApproval || approval.decision == "拒绝" || approval.decision == "过期"
			switch approval.operation {
			case resultOperationApprovedMissing:
				approvedWithoutReceipt = true
			case resultOperationExactSuccess:
				approvedSuccess = true
			case resultOperationPending, resultOperationDispatched, resultOperationUnknown, resultOperationBindingUnknown, resultOperationApprovalUnknown:
				unresolved = true
			case "失败回执", "已取消", "冲突", "配额拒绝", "已取代":
				unsuccessful = true
			}
		}
	}
	if checksFailed {
		notices = append(notices, "有检查未通过，可在任务详情查看。")
	}
	if coverageGap && passedChecks > 0 {
		if finalSnapshotGap {
			notices = append(notices, fmt.Sprintf("有 %d 项检查的通过记录，尚未核对这些记录是否对应最终成果。", passedChecks))
		} else {
			notices = append(notices, fmt.Sprintf("已核实最终成果通过了 %d 项检查。", passedChecks))
		}
	}
	if coverageGap {
		notices = append(notices, "检查是否覆盖全部要求尚未核实。")
	}
	if deniedApproval {
		notices = append(notices, "有操作未获批准。")
	}
	if approvedWithoutReceipt {
		notices = append(notices, "有已批准的操作缺少执行回执，不能确认执行成功。")
	}
	if unresolved {
		notices = append(notices, "有操作的结果尚未确认，不要视为已经生效。")
	}
	if unsuccessful {
		notices = append(notices, "有操作未成功，详情可在任务记录中查看。")
	}
	if approvedSuccess && !unresolved && !unsuccessful && !approvedWithoutReceipt {
		notices = append(notices, "有已批准的操作已确认执行成功。")
	}
	if artifacts {
		notices = append(notices, "可在任务详情查看成果。")
	}

	summary := strings.TrimSpace(reply)
	suffix := ""
	if len(notices) != 0 {
		suffix = "\n\n" + strings.Join(notices, " ")
	}
	available := app.MaxConversationResultReviewReplyRunes - utf8.RuneCountInString(suffix)
	runes := []rune(summary)
	if len(runes) > available {
		summary = string(runes[:available-1]) + "…"
	}
	return summary + suffix
}

func (s *Store) publishConversationResultReviewInTx(ctx context.Context, tx pgx.Tx, claim app.ConversationRouteClaim, reply string) error {
	if claim.Input.ResultReviewID == "" || !app.ValidConversationResultReviewReply(reply) {
		return domain.InvalidArgument("result_review", "task result review reply is invalid")
	}
	review, err := loadConversationTaskResultReviewInTx(ctx, tx, claim, s.operationResultSealer.Load())
	if err != nil {
		return err
	}
	if review == nil {
		return domain.NewError(domain.CodeConflict, "task result review sources are no longer current")
	}
	var replyMessageID, state string
	if err := tx.QueryRow(ctx, `SELECT message_id,state FROM conversation_result_batches
WHERE message_id=$1 AND trigger_message_id=$2 FOR UPDATE`, claim.Input.ResultReviewID, claim.Message.ID).
		Scan(&replyMessageID, &state); err != nil || state != "processing" {
		return domain.NewError(domain.CodeConflict, "task result review is no longer pending")
	}
	validSources := make(map[conversationReviewSourceIdentity]struct{}, len(review.Sources))
	for _, source := range review.Sources {
		validSources[conversationReviewSourceIdentity{TaskID: source.TaskID, TaskRevision: source.TaskRevision}] = struct{}{}
	}
	rows, err := tx.Query(ctx, `SELECT task_id,task_revision FROM conversation_result_sources
WHERE batch_message_id=$1 AND state='pending' ORDER BY source_order FOR UPDATE`, replyMessageID)
	if err != nil {
		return fmt.Errorf("lock sources before publishing task result review: %w", err)
	}
	var sourceIdentities []conversationReviewSourceIdentity
	for rows.Next() {
		var identity conversationReviewSourceIdentity
		if err := rows.Scan(&identity.TaskID, &identity.TaskRevision); err != nil {
			rows.Close()
			return fmt.Errorf("read source before publishing task result review: %w", err)
		}
		if _, ok := validSources[identity]; ok {
			sourceIdentities = append(sourceIdentities, identity)
		} else if _, err := tx.Exec(ctx, `UPDATE conversation_result_sources SET state='superseded'
WHERE batch_message_id=$1 AND task_id=$2 AND task_revision=$3 AND state='pending'`, replyMessageID, identity.TaskID, identity.TaskRevision); err != nil {
			rows.Close()
			return fmt.Errorf("supersede stale task result review source: %w", err)
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return fmt.Errorf("iterate task result review sources before publish: %w", err)
	}
	if len(sourceIdentities) == 0 {
		if _, err := tx.Exec(ctx, `UPDATE conversation_result_batches SET state='superseded',updated_at=clock_timestamp()
WHERE message_id=$1 AND state='processing'`, replyMessageID); err != nil {
			return fmt.Errorf("finish superseded task result review: %w", err)
		}
		return finishConversationRoute(ctx, tx, claim, "routed", "", "", true)
	}
	validationStates := make([]app.TaskValidationState, 0, len(review.Sources))
	deliveryFacts := make([]conversationResultDeliveryFacts, 0, len(review.Sources))
	for _, source := range review.Sources {
		state, err := conversationTaskResultValidationStateInTx(ctx, tx, claim.Message.OwnerID, source)
		if err != nil {
			return err
		}
		validationStates = append(validationStates, state)
		facts, err := s.conversationResultDeliveryFactsInTx(ctx, tx, claim.Message.OwnerID, source)
		if err != nil {
			return err
		}
		if state == app.TaskValidationPending {
			facts.independentReviewPending, err = conversationResultIndependentReviewPendingInTx(ctx, tx, claim.Message.OwnerID, source)
			if err != nil {
				return err
			}
		}
		deliveryFacts = append(deliveryFacts, facts)
	}
	// Every result is paired with its current verification state before publish.
	if err := app.ValidateConversationResultDelivery(review.Sources, validationStates); err != nil {
		return err
	}
	receipt := conversationTaskResultReceiptWithDeliveryFacts(reply, review.Sources, validationStates, deliveryFacts)
	if !app.ValidConversationResultReviewReply(receipt) {
		return domain.InvalidArgument("result_review", "task result review receipt is invalid")
	}
	validSourcesByIdentity := make(map[conversationReviewSourceIdentity]app.ConversationTaskResultSource, len(review.Sources))
	for _, source := range review.Sources {
		identity := conversationReviewSourceIdentity{TaskID: source.TaskID, TaskRevision: source.TaskRevision}
		validSourcesByIdentity[identity] = source
	}
	publicationSources := append([]conversationReviewSourceIdentity(nil), sourceIdentities...)
	sort.Slice(publicationSources, func(i, j int) bool {
		if publicationSources[i].TaskID != publicationSources[j].TaskID {
			return publicationSources[i].TaskID < publicationSources[j].TaskID
		}
		return publicationSources[i].TaskRevision < publicationSources[j].TaskRevision
	})
	replayedMessage := false
	for _, identity := range publicationSources {
		source, exists := validSourcesByIdentity[identity]
		if !exists {
			return domain.NewError(domain.CodeConflict, "task result review source changed before publication")
		}
		publication, err := claimTaskOutcomePublicationSlotInTx(ctx, tx, claim.Message.OwnerID, source.TaskID,
			source.TaskRevision, taskOutcomePublicationFinal, "conversation_result_review", replyMessageID, replyMessageID, receipt)
		if err != nil {
			return err
		}
		switch publication.Disposition {
		case taskOutcomePublicationClaimed:
		case taskOutcomePublicationReplay:
			replayedMessage = true
		case taskOutcomePublicationSuperseded:
			return domain.NewError(domain.CodeConflict, "a final Task outcome superseded this conversation result review")
		default:
			return domain.NewError(domain.CodeConflict, "Task outcome publication disposition is invalid")
		}
	}
	for _, source := range review.Sources {
		var interruptedMessageID string
		err := tx.QueryRow(ctx, `UPDATE conversation_messages message SET output_status='interrupted'
FROM task_assistant_message_snapshots snapshot
WHERE snapshot.task_id=$1 AND snapshot.status='streaming' AND snapshot.content<>''
 AND message.id=snapshot.message_id AND message.task_id=snapshot.task_id AND message.owner_id=$2
 AND message.actor_id=$3 AND message.conversation_id=$4 AND message.output_status='streaming'
 AND message.output_task_revision=COALESCE(snapshot.task_revision,0) AND message.content=snapshot.content
RETURNING message.id`, source.TaskID, claim.Message.OwnerID, claim.Message.ActorID, claim.Message.ConversationID).Scan(&interruptedMessageID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("preserve interrupted conversation message: %w", err)
		}
		if interruptedMessageID != "" {
			if err := recordAccountObjectChanges(ctx, tx, accountObjectChange{OwnerID: claim.Message.OwnerID,
				ObjectType: "message", ObjectID: interruptedMessageID, Operation: "upsert"}); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE task_assistant_message_snapshots SET status='interrupted',updated_at=clock_timestamp()
WHERE task_id=$1 AND status='streaming' AND content<>''`, source.TaskID); err != nil {
			return fmt.Errorf("preserve interrupted conversation stream: %w", err)
		}
	}
	message := conversation.Message{ID: replyMessageID, OwnerID: claim.Message.OwnerID, ActorID: claim.Message.ActorID,
		ConversationID: claim.Message.ConversationID, Role: conversation.RoleAssistant, Content: receipt,
		SourceKind: "conversation", DeliveryStatus: conversation.DeliveryApplied}
	if replayedMessage {
		var matches bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM conversation_messages
WHERE id=$1 AND owner_id=$2 AND actor_id=$3 AND conversation_id=$4 AND role='assistant'
  AND content=$5 AND source_kind='conversation' AND delivery_status='applied')`, replyMessageID,
			claim.Message.OwnerID, claim.Message.ActorID, claim.Message.ConversationID, receipt).Scan(&matches); err != nil {
			return fmt.Errorf("verify replayed task result review message: %w", err)
		}
		if !matches {
			return domain.NewError(domain.CodeIdempotencyConflict, "Task outcome slot does not match its result review message")
		}
	} else if err := insertMessage(ctx, tx, message); err != nil {
		return err
	}
	for _, identity := range sourceIdentities {
		result, err := tx.Exec(ctx, `UPDATE conversation_result_sources SET state='published'
WHERE batch_message_id=$1 AND task_id=$2 AND task_revision=$3 AND state='pending'`, replyMessageID, identity.TaskID, identity.TaskRevision)
		if err != nil || result.RowsAffected() != 1 {
			return domain.NewError(domain.CodeConflict, "task result review source changed before publish")
		}
	}
	result, err := tx.Exec(ctx, `UPDATE conversation_result_batches SET state='published',published_message_id=message_id,updated_at=clock_timestamp()
WHERE message_id=$1 AND trigger_message_id=$2 AND state='processing'`, replyMessageID, claim.Message.ID)
	if err != nil || result.RowsAffected() != 1 {
		return domain.NewError(domain.CodeConflict, "task result review changed before publish")
	}
	if !replayedMessage {
		if err := recordAccountObjectChanges(ctx, tx,
			accountObjectChange{OwnerID: claim.Message.OwnerID, ObjectType: "message", ObjectID: replyMessageID, Operation: "upsert"},
			accountObjectChange{OwnerID: claim.Message.OwnerID, ObjectType: "conversation", ObjectID: claim.Message.ConversationID, Operation: "upsert"}); err != nil {
			return err
		}
	}
	return finishConversationRoute(ctx, tx, claim, "routed", "", "", true)
}
