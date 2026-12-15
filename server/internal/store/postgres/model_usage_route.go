package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/personal"
	"morde/server/internal/domain/project"
	"morde/server/internal/domain/task"
)

func resolveRouteModelInTx(ctx context.Context, tx pgx.Tx, claim app.ConversationRouteClaim) (string, error) {
	selected := claim.Input.ModelID
	if selected == "" && claim.Input.ResultReviewID != "" {
		err := tx.QueryRow(ctx, `SELECT t.model_id
FROM conversation_result_batches b
JOIN conversation_result_sources s ON s.batch_message_id=b.message_id AND s.owner_id=b.owner_id
 AND s.actor_id=b.actor_id AND s.conversation_id=b.conversation_id AND s.state='pending'
JOIN tasks t ON t.id=s.task_id AND t.owner_id=s.owner_id AND t.initiator_id=s.actor_id AND t.conversation_id=s.conversation_id
WHERE b.message_id=$1 AND b.service_instance_id=$2::uuid AND b.owner_id=$3 AND b.actor_id=$4 AND b.conversation_id=$5
ORDER BY s.source_order DESC, s.task_id LIMIT 1`, claim.Input.ResultReviewID, claim.ServiceInstanceID,
			claim.Message.OwnerID, claim.Message.ActorID, claim.Message.ConversationID).Scan(&selected)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return "", fmt.Errorf("read result review model: %w", err)
		}
	}
	if selected == "" {
		if err := tx.QueryRow(ctx, `SELECT COALESCE((SELECT selected_model_id FROM user_preferences WHERE user_id=$1),'')`, claim.Message.ActorID).Scan(&selected); err != nil {
			return "", fmt.Errorf("read route model preference: %w", err)
		}
	}
	if selected == "" {
		if err := tx.QueryRow(ctx, `SELECT COALESCE(model_connection_id,'') FROM admin_model_defaults WHERE id=1 FOR SHARE`).Scan(&selected); err != nil {
			return "", fmt.Errorf("read route model default: %w", err)
		}
	}
	if selected == "" {
		rows, err := tx.Query(ctx, `SELECT id FROM model_connections WHERE (owner_id IS NULL OR owner_id=$1)
 AND checked_at IS NOT NULL AND capability_text ORDER BY id LIMIT 2`, claim.Message.ActorID)
		if err != nil {
			return "", fmt.Errorf("find route text model: %w", err)
		}
		defer rows.Close()
		var choices []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return "", fmt.Errorf("read route text model: %w", err)
			}
			choices = append(choices, id)
		}
		if err := rows.Err(); err != nil {
			return "", fmt.Errorf("read route text models: %w", err)
		}
		if len(choices) != 1 {
			return "", domain.NewError(domain.CodeInvalidState, "a route model must be selected")
		}
		selected = choices[0]
	}
	if !domain.ValidModelConnectionID(selected) {
		return "", domain.NewError(domain.CodeInvalidState, "selected route model is unavailable")
	}
	var allowed bool
	if err := tx.QueryRow(ctx, `SELECT (owner_id IS NULL OR owner_id=$2) AND checked_at IS NOT NULL AND capability_text
FROM model_connections WHERE id=$1 FOR SHARE`, selected, claim.Message.ActorID).Scan(&allowed); err != nil || !allowed {
		return "", domain.NewError(domain.CodeInvalidState, "selected route model is unavailable")
	}
	return selected, nil
}

func (s *Store) ResolveConversationRouteModel(ctx context.Context, claim app.ConversationRouteClaim) (string, error) {
	var selected string
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := lockConversationRouteClaim(ctx, tx, claim); err != nil {
			return err
		}
		var err error
		selected, err = resolveRouteModelInTx(ctx, tx, claim)
		return err
	})
	return selected, err
}

func conversationRouteCandidateSubset[T any](all, included []T) bool {
	index := 0
	for _, candidate := range all {
		if index < len(included) && reflect.DeepEqual(candidate, included[index]) {
			index++
		}
	}
	return index == len(included)
}

func conversationRouteRequestCandidateSubset(all, included []app.ConversationRouteRequestCandidate) bool {
	byID := make(map[string]app.ConversationRouteRequestCandidate, len(all))
	for _, candidate := range all {
		byID[candidate.MessageID] = candidate
	}
	for _, candidate := range included {
		current, ok := byID[candidate.MessageID]
		if !ok || !sameConversationRouteRequestIdentity(current, candidate) {
			return false
		}
	}
	return true
}

func sameConversationRouteRequestIdentity(first, second app.ConversationRouteRequestCandidate) bool {
	for _, candidate := range []*app.ConversationRouteRequestCandidate{&first, &second} {
		candidate.RoutingStatus = ""
		candidate.TaskID, candidate.TaskStatus = "", ""
		candidate.DirectReply, candidate.AggregationWaiting, candidate.AggregationClosed = false, false, false
	}
	return reflect.DeepEqual(first, second)
}

func normalizeConversationRouteRequestCandidate(candidate app.ConversationRouteRequestCandidate) app.ConversationRouteRequestCandidate {
	candidate.RoutingStatus = app.NormalizeConversationRouteStatusForClassification(candidate.RoutingStatus)
	if candidate.RoutingStatus == conversation.RoutingPending {
		candidate.DirectReply = false
	}
	return candidate
}

func conversationRouteSnapshotsMatch(first, second app.ConversationRouteSnapshot) bool {
	for _, snapshot := range []*app.ConversationRouteSnapshot{&first, &second} {
		snapshot.Context.RequestCandidates = append([]app.ConversationRouteRequestCandidate(nil), snapshot.Context.RequestCandidates...)
		for index := range snapshot.Context.RequestCandidates {
			snapshot.Context.RequestCandidates[index] = normalizeConversationRouteRequestCandidate(snapshot.Context.RequestCandidates[index])
		}
	}
	return reflect.DeepEqual(first, second)
}

func conversationRouteHistoryProjectionMatches(expected, actual []app.ConversationRouteHistory, incomplete bool) bool {
	index := 0
	for _, item := range actual {
		for index < len(expected) && expected[index].MessageID != item.MessageID {
			if !incomplete {
				return false
			}
			index++
		}
		if index == len(expected) {
			return false
		}
		original := expected[index]
		index++
		contentMatches := item.Content == original.Content
		blanked := incomplete && item.Content == "" && item.Truncated
		canonicalPreview := false
		if incomplete && item.Truncated && item.Content != "" && !contentMatches && int64(len(item.Content)) <= original.ContentBytes {
			preview, truncated := app.ConversationRouteTextPreview(original.Content, app.ConversationRouteHistoryPreviewBytes)
			canonicalPreview = truncated && item.Content == preview
		}
		if int64(len(item.Content)) > original.ContentBytes ||
			(!contentMatches && !blanked && !canonicalPreview) ||
			(item.Truncated != original.Truncated && !blanked && !canonicalPreview) {
			return false
		}
		item.Content, item.Truncated = original.Content, original.Truncated
		if !reflect.DeepEqual(item, original) {
			return false
		}
	}
	return incomplete || index == len(expected)
}

func checkConversationRouteModelFence(ctx context.Context, tx pgx.Tx, fence app.ConversationRouteModelFence, modelID string, sealer *app.Sealer) error {
	claim, value := fence.Claim, fence.Context
	if value.ActorID != claim.Message.ActorID || value.ReferenceTaskID != claim.Input.ReferenceTaskID ||
		(value.ContentTruncated && len(value.ContentSources) == 0 && value.CurrentMessageID != claim.Message.ID) ||
		(value.ContentTruncated && len(value.ContentSources) != 0 && value.CurrentMessageID != "") ||
		value.ModelID != modelID || len(value.History) > 100 || len(value.Candidates) > 100 {
		return domain.InvalidArgument("route_context", "route model context is invalid")
	}
	if _, err := app.ConversationRouteModelRequest(value); err != nil {
		return err
	}
	if err := lockConversationRouteClaim(ctx, tx, claim); err != nil {
		return err
	}
	selected, err := resolveRouteModelInTx(ctx, tx, claim)
	if err != nil || selected != modelID {
		return domain.NewError(domain.CodeInvalidState, "route model selection changed")
	}
	snapshot, err := loadConversationRouteSnapshotInTx(ctx, tx, claim, true, sealer)
	if err != nil {
		return err
	}
	expected := snapshot.Context
	expected.ModelID = modelID
	if err := checkConversationRoutePersonalProjection(ctx, tx, claim, value); err != nil {
		return err
	}
	expected.ConversationID = value.ConversationID
	expected.PersonalPreferences = value.PersonalPreferences
	if !conversationRouteModelContentProjectionMatches(&expected, value, claim) {
		return domain.NewError(domain.CodeConflict, "authorized route message source changed")
	}
	if claim.Input.ResultReviewID == "" && claim.RouteAttempt > 0 {
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM conversation_route_model_calls
WHERE message_id=$1 AND actor_id=$2 AND state='settled' AND attempt=$3
 AND phase IN ('normal','missing_predecessor') AND decision->>'invalid_output'='true')`,
			claim.Message.ID, claim.Message.ActorID, claim.RouteAttempt-1).Scan(&expected.Repair); err != nil {
			return fmt.Errorf("read authorized route repair state: %w", err)
		}
	}
	if value.FailureDiagnosis != nil {
		if claim.Input.ResultReviewID != "" || claim.RouteAttempt < 1 {
			return domain.NewError(domain.CodeConflict, "authorized route failure diagnosis changed")
		}
		var outputCategory string
		err := tx.QueryRow(ctx, `SELECT decision->>'invalid_output_category' FROM conversation_route_model_calls
WHERE message_id=$1 AND actor_id=$2 AND state='settled' AND phase='normal' AND attempt=$3
 AND decision->>'invalid_output'='true'`, claim.Message.ID, claim.Message.ActorID, claim.RouteAttempt).
			Scan(&outputCategory)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeConflict, "authorized route failure diagnosis changed")
		}
		if err != nil {
			return fmt.Errorf("read authorized route failure diagnosis: %w", err)
		}
		diagnosis := app.ConversationRouteFailureDiagnosis{Code: "invalid_model_output", OutputCategory: outputCategory}
		if !app.ValidConversationRouteFailureDiagnosis(diagnosis) || *value.FailureDiagnosis != diagnosis {
			return domain.NewError(domain.CodeConflict, "authorized route failure diagnosis changed")
		}
		expected.FailureDiagnosis = &diagnosis
	}
	if value.SummaryVersion > 0 {
		if snapshot.Summary == nil || snapshot.Summary.Version != value.SummaryVersion ||
			!bytes.Equal(snapshot.Summary.SummarySHA256, value.SummarySHA256) ||
			!bytes.Equal(snapshot.Summary.SourcesSHA256, value.SummarySourcesSHA256) {
			return domain.NewError(domain.CodeConflict, "authorized route summary changed")
		}
		sourceReferences, sourceReferenceCount, sourceReferencesIncomplete, err :=
			app.ProjectConversationRouteSummarySourceReferences(snapshot.Summary.Sources, snapshot.Summary.SourcesSHA256)
		if err != nil || !reflect.DeepEqual(sourceReferences, value.SummarySourceRefs) ||
			sourceReferenceCount != value.SummarySourceRefsCount || sourceReferencesIncomplete != value.SummarySourceRefsIncomplete {
			return domain.NewError(domain.CodeConflict, "authorized route summary source references changed")
		}
		expected.SummaryText = value.SummaryText
		expected.SummarySourceRefs = sourceReferences
		expected.SummarySourceRefsCount = sourceReferenceCount
		expected.SummarySourceRefsIncomplete = sourceReferencesIncomplete
		expected.History = app.ConversationRouteHistoryWithoutSummarySources(expected.History, snapshot.Summary.Sources)
	} else {
		expected.SummaryVersion, expected.SummarySHA256, expected.SummarySourcesSHA256, expected.SummaryText = 0, nil, nil, ""
	}
	if !conversationRouteCandidateSubset(expected.Candidates, value.Candidates) {
		return domain.NewError(domain.CodeConflict, "authorized route tasks changed")
	}
	if !conversationRouteRequestCandidateSubset(expected.RequestCandidates, value.RequestCandidates) {
		return domain.NewError(domain.CodeConflict, "authorized route requests changed")
	}
	if !conversationRouteCandidateSubset(expected.AggregationCandidates, value.AggregationCandidates) {
		return domain.NewError(domain.CodeConflict, "authorized route aggregation candidates changed")
	}
	taskCandidatesOmitted := len(value.Candidates) < len(expected.Candidates)
	requestCandidatesOmitted := len(value.RequestCandidates) < len(expected.RequestCandidates)
	candidatesOmitted := taskCandidatesOmitted || requestCandidatesOmitted ||
		len(value.AggregationCandidates) < len(expected.AggregationCandidates)
	if value.CandidateSetIncomplete != (expected.CandidateSetIncomplete || candidatesOmitted) {
		return domain.NewError(domain.CodeConflict, "authorized route candidate completeness changed")
	}
	if value.TaskCandidateSetIncomplete != (expected.TaskCandidateSetIncomplete || taskCandidatesOmitted) ||
		value.RequestCandidateSetIncomplete != (expected.RequestCandidateSetIncomplete || requestCandidatesOmitted) {
		return domain.NewError(domain.CodeConflict, "authorized route candidate list completeness changed")
	}
	containsTask := func(items []app.ConversationRouteCandidate, id string) bool {
		for _, item := range items {
			if item.TaskID == id {
				return true
			}
		}
		return false
	}
	containsRequest := func(items []app.ConversationRouteRequestCandidate, id string) bool {
		for _, item := range items {
			if item.MessageID == id {
				return true
			}
		}
		return false
	}
	containsActiveTaskControlEvidence := func(candidate app.ConversationRouteCandidate) bool {
		for _, prior := range expected.RequestCandidates {
			if prior.TaskID != candidate.TaskID || prior.TaskStatus != task.StatusRunning || !prior.SameControlScope || !prior.SameAuthorization ||
				prior.RequestInput.ModelID != expected.CurrentRequestModelID || prior.RequestInput.TimeZone != expected.TimeZone {
				continue
			}
			if containsRequest(value.RequestCandidates, prior.MessageID) {
				return true
			}
		}
		return false
	}
	for _, candidate := range expected.Candidates {
		if candidate.InitiatorID == expected.ActorID && candidate.Status == task.StatusRunning &&
			!containsActiveTaskControlEvidence(candidate) {
			for _, prior := range expected.RequestCandidates {
				if prior.TaskID == candidate.TaskID && prior.TaskStatus == task.StatusRunning && prior.SameControlScope && prior.SameAuthorization &&
					prior.RequestInput.ModelID == expected.CurrentRequestModelID && prior.RequestInput.TimeZone == expected.TimeZone {
					return domain.NewError(domain.CodeConflict, "active Task control evidence was omitted")
				}
			}
		}
	}
	if (containsTask(expected.Candidates, expected.ReferenceTaskID) && !containsTask(value.Candidates, expected.ReferenceTaskID)) ||
		(containsTask(expected.Candidates, expected.PreviousTaskID) && !containsTask(value.Candidates, expected.PreviousTaskID)) ||
		(containsRequest(expected.RequestCandidates, expected.PreviousMessageID) && !containsRequest(value.RequestCandidates, expected.PreviousMessageID)) {
		return domain.NewError(domain.CodeConflict, "explicit route candidate was omitted")
	}
	expected.Candidates = value.Candidates
	expected.RequestCandidates = value.RequestCandidates
	expected.AggregationCandidates = value.AggregationCandidates
	// This only selects the bounded model-input projection. Candidate identity,
	// authorization and contents above are still revalidated from the snapshot.
	expected.CompactPriorRequestPreviews = value.CompactPriorRequestPreviews
	expected.CandidateSetIncomplete = value.CandidateSetIncomplete
	expected.TaskCandidateSetIncomplete = value.TaskCandidateSetIncomplete
	expected.RequestCandidateSetIncomplete = value.RequestCandidateSetIncomplete
	expected.HistoryIncomplete = expected.HistoryIncomplete || value.HistoryIncomplete
	if expected.PendingPredecessor != nil && value.PendingPredecessor != nil && value.HistoryIncomplete &&
		expected.PendingPredecessor.WithoutQuote() == *value.PendingPredecessor {
		expected.PendingPredecessor = value.PendingPredecessor
	}
	if !conversationRouteHistoryProjectionMatches(expected.History, value.History, value.HistoryIncomplete) {
		return domain.NewError(domain.CodeConflict, "authorized route history changed")
	}
	expected.History = value.History
	if snapshot.PreviousCycle || !reflect.DeepEqual(expected, value) {
		return domain.NewError(domain.CodeConflict, "authorized route context changed")
	}
	if claim.Input.PreviousClientMessageID == "" {
		if value.PreviousUnresolved {
			return domain.InvalidArgument("route_context", "route predecessor status is invalid")
		}
	} else {
		var state string
		err := tx.QueryRow(ctx, `SELECT r.state FROM conversation_message_routes r
JOIN conversation_messages m ON m.id=r.message_id
WHERE r.service_instance_id=$1::uuid AND r.actor_id=$2 AND r.conversation_id=$3 AND r.client_message_id=$4
  AND r.owner_id=$5 FOR SHARE OF r`, claim.ServiceInstanceID, claim.Message.ActorID, claim.Message.ConversationID,
			claim.Input.PreviousClientMessageID, claim.Message.OwnerID).Scan(&state)
		if value.PreviousMissing {
			if !errors.Is(err, pgx.ErrNoRows) || !value.PreviousUnresolved {
				return domain.NewError(domain.CodeConflict, "route predecessor changed or is unavailable")
			}
		} else if err != nil || (state != "routed") != value.PreviousUnresolved {
			return domain.NewError(domain.CodeConflict, "route predecessor changed or is unavailable")
		}
	}
	for _, item := range value.History {
		var valid bool
		err := tx.QueryRow(ctx, `SELECT m.conversation_id=$2 AND m.owner_id=$3 AND m.sequence=$4 AND m.role=$6
 AND (m.content=$7 OR $12::bool)
 AND (m.sequence<$5 OR (m.sequence>$5 AND m.actor_id=$8 AND m.role='user' AND EXISTS (
   SELECT 1 FROM conversation_message_routes predecessor WHERE predecessor.message_id=m.id
    AND predecessor.service_instance_id=$9::uuid AND predecessor.owner_id=$3 AND predecessor.actor_id=$8
    AND predecessor.conversation_id=$2 AND predecessor.client_message_id=$11)))
 AND (octet_length(m.content)<=4096 OR $12::bool OR (m.sequence>$5 AND m.actor_id=$8 AND m.role='user' AND EXISTS (
   SELECT 1 FROM conversation_message_routes predecessor WHERE predecessor.message_id=m.id
    AND predecessor.service_instance_id=$9::uuid AND predecessor.owner_id=$3 AND predecessor.actor_id=$8
    AND predecessor.conversation_id=$2 AND predecessor.client_message_id=$11))) AND (
  (m.actor_id=$8 AND (m.task_id IS NULL OR t.initiator_id=$8)
   AND (m.role='user' OR (m.role='assistant' AND (
    ($13::text='' AND m.task_id IS NULL AND m.source_kind='conversation' AND m.delivery_status='applied')
    OR (m.output_status IS NULL AND (t.status='completed' OR EXISTS (
     SELECT 1 FROM conversation_result_batches batch WHERE batch.message_id=m.id AND batch.published_message_id=m.id
      AND batch.state='published' AND batch.service_instance_id=$9::uuid
      AND batch.owner_id=m.owner_id AND batch.conversation_id=m.conversation_id AND batch.actor_id=m.actor_id
      AND EXISTS (SELECT 1 FROM conversation_result_sources source WHERE source.batch_message_id=batch.message_id
        AND source.owner_id=batch.owner_id AND source.conversation_id=batch.conversation_id AND source.actor_id=batch.actor_id AND source.state='published')
    ))) OR (m.output_status='completed' AND t.initiator_id=m.actor_id AND EXISTS (
     SELECT 1 FROM task_events event WHERE event.task_id=m.task_id AND event.sequence=m.output_result_event_sequence
      AND event.task_revision=m.output_task_revision AND event.event_type='task.result'
      AND event.result_content_sha256=sha256(convert_to(m.content,'UTF8'))
    ))
   ))))
  OR (m.actor_id<>$8 AND $10<>'' AND m.source_kind NOT IN ('history_import','legacy_instant')
   AND EXISTS (SELECT 1 FROM conversations project_scope WHERE project_scope.id=m.conversation_id
    AND project_scope.owner_id=m.owner_id AND project_scope.project_id=$10)
   AND (`+projectSharedHistoryEvidenceSQL+`))
 )
FROM conversation_messages m LEFT JOIN tasks t ON t.id=m.task_id AND t.owner_id=m.owner_id AND t.conversation_id=m.conversation_id
WHERE m.id=$1 FOR SHARE OF m`, item.MessageID, claim.Message.ConversationID, claim.Message.OwnerID,
			item.Sequence, claim.Message.Sequence, string(item.Role), item.Content, claim.Message.ActorID, claim.ServiceInstanceID,
			claim.Input.ProjectID, claim.Input.PreviousClientMessageID, item.Truncated, claim.Input.ResultReviewID).Scan(&valid)
		if err != nil || !valid {
			return domain.NewError(domain.CodeUnauthenticated, "route history is unavailable")
		}
	}
	for _, candidate := range value.Candidates {
		var valid bool
		err := tx.QueryRow(ctx, `SELECT conversation_id=$2 AND owner_id=$3 AND initiator_id=$4 AND status=$5
 AND desired_revision=$6 AND objective=$7 FROM tasks WHERE id=$1 FOR SHARE`, candidate.TaskID,
			claim.Message.ConversationID, claim.Message.OwnerID, claim.Message.ActorID,
			string(candidate.Status), candidate.Revision, candidate.Objective).Scan(&valid)
		if err != nil || !valid {
			return domain.NewError(domain.CodeConflict, "route candidate changed")
		}
	}
	return nil
}

// Only the Worker may enrich the database snapshot with personal preferences.
// Check their exact authorized source under the same transaction before
// admitting the enriched context as a model input.
func checkConversationRoutePersonalProjection(ctx context.Context, tx pgx.Tx, claim app.ConversationRouteClaim,
	value app.ConversationRouteContext) error {
	preferences := value.PersonalPreferences
	if value.ConversationID != "" && value.ConversationID != claim.Message.ConversationID {
		return domain.NewError(domain.CodeConflict, "conversation personal context identity changed")
	}
	if preferences == nil {
		return nil
	}
	if claim.Input.ProjectID != "" || claim.Message.ActorID != claim.Message.OwnerID ||
		value.ConversationID != claim.Message.ConversationID || preferences.OwnerID != claim.Message.OwnerID ||
		preferences.ConversationID != claim.Message.ConversationID || preferences.TokenID != claim.Authorization.TokenID ||
		string(preferences.CredentialKind) != claim.Authorization.Kind || preferences.AuthorizationVersion != claim.Authorization.Version ||
		preferences.SettingsRevision < 0 || preferences.DataWatermark < 0 || len(preferences.Items) > 8 ||
		(!preferences.MemoryEnabled && len(preferences.Items) != 0) {
		return domain.NewError(domain.CodeForbidden, "conversation personal context is not authorized")
	}
	if err := requireConversationRouteScope(ctx, tx, claim, identity.ScopeTaskRead); err != nil {
		return errors.Join(app.ErrMainAgentReplyAuthorizationChanged, err)
	}
	if len(preferences.Items) == 0 {
		if _, err := tx.Exec(ctx, `INSERT INTO account_change_counters (service_instance_id,owner_id,last_sequence)
VALUES ($1::uuid,$2,0) ON CONFLICT (service_instance_id,owner_id) DO NOTHING`, claim.ServiceInstanceID, claim.Message.OwnerID); err != nil {
			return err
		}
		var sequence int64
		if err := tx.QueryRow(ctx, `SELECT last_sequence FROM account_change_counters WHERE service_instance_id=$1::uuid AND owner_id=$2 FOR SHARE`,
			claim.ServiceInstanceID, claim.Message.OwnerID).Scan(&sequence); err != nil {
			return err
		}
		enabled, revision, err := conversationRouteMemorySettingInTx(ctx, tx, claim.ServiceInstanceID, claim.Message.OwnerID)
		if err != nil {
			return err
		}
		if enabled != preferences.MemoryEnabled || revision != preferences.SettingsRevision {
			return errors.Join(app.ErrMainAgentReplyPrivacyChanged, domain.NewError(domain.CodeConflict, "conversation memory setting changed"))
		}
		return nil
	}
	if err := lockConversationRoutePersonalPreferences(ctx, tx, claim,
		app.ConversationRouteSnapshot{Context: app.ConversationRouteContext{PersonalPreferences: preferences}}); err != nil {
		return mainAgentTurnPrivacyError(err)
	}
	for _, item := range preferences.Items {
		var body []byte
		err := tx.QueryRow(ctx, `SELECT body FROM personal_objects WHERE service_instance_id=$1::uuid AND owner_id=$2
 AND object_type=$3 AND object_id=$4`, claim.ServiceInstanceID, claim.Message.OwnerID, personal.ObjectTypeMemory, item.ObjectID).Scan(&body)
		var saved struct {
			Content  string  `json:"content"`
			Category *string `json:"category"`
		}
		if err != nil || personal.ValidateObjectBody(personal.ObjectTypeMemory, item.ObjectID, body) != nil ||
			json.Unmarshal(body, &saved) != nil || saved.Category == nil || *saved.Category != "preference" {
			return domain.NewError(domain.CodeConflict, "conversation preference source is unavailable")
		}
		preview, _ := app.ConversationRouteTextPreview(saved.Content, 512)
		if preview != item.Content {
			return domain.NewError(domain.CodeConflict, "conversation preference content changed")
		}
	}
	return nil
}

func conversationRouteModelContentProjectionMatches(expected *app.ConversationRouteContext, actual app.ConversationRouteContext,
	claim app.ConversationRouteClaim) bool {
	if expected == nil {
		return false
	}
	if !actual.ContentTruncated {
		return actual.Content == expected.Content
	}
	digest := sha256.Sum256([]byte(expected.Content))
	if expected.ContentTruncated || expected.Content == "" || actual.ContentBytes != int64(len(expected.Content)) ||
		len(actual.ContentSHA256) != sha256.Size || !bytes.Equal(actual.ContentSHA256, digest[:]) {
		return false
	}
	if len(expected.ContentSources) == 0 {
		if actual.CurrentMessageID != claim.Message.ID || len(actual.ContentSources) != 0 {
			return false
		}
	} else if actual.CurrentMessageID != "" || !reflect.DeepEqual(expected.ContentSources, actual.ContentSources) {
		return false
	}
	previewMatched := false
	for _, budget := range []int{app.ConversationRouteCurrentMessagePreviewBytes, 1024} {
		preview, truncated := app.ConversationRouteTextPreview(expected.Content, budget)
		if truncated && actual.Content == preview {
			previewMatched = true
			break
		}
	}
	if !previewMatched {
		return false
	}
	expected.Content = actual.Content
	expected.ContentSHA256 = append([]byte(nil), actual.ContentSHA256...)
	expected.ContentBytes = actual.ContentBytes
	expected.ContentTruncated = true
	expected.CurrentMessageID = actual.CurrentMessageID
	return true
}

func conversationRouteModelPhase(value app.ConversationRouteContext) string {
	if value.FailureDiagnosis != nil {
		return "failure_explanation"
	}
	if value.ResultReview != nil && value.ResultReview.RetryAttempt > 0 {
		return fmt.Sprintf("result_review_%d", value.ResultReview.RetryAttempt)
	}
	if value.PreviousMissing {
		return "missing_predecessor"
	}
	return "normal"
}

func (s *Store) PrepareConversationRouteModelCall(ctx context.Context, call app.ModelCallReservation, projectCall *app.ProjectModelReservation) (*app.ConversationRouteDecision, error) {
	if call.Source != app.ModelCallRoute || call.Route == nil || call.OwnerID != call.Route.Claim.Message.ActorID ||
		call.ProjectID != call.Route.Claim.Input.ProjectID || len(call.RequestDigest) != 32 || call.ReservedTokens < 1 ||
		(call.LegacyCallID == "") != (len(call.LegacyDigest) == 0) || (call.LegacyCallID != "" &&
		(!strings.HasPrefix(call.LegacyCallID, "route_") || len(call.LegacyDigest) != 32 ||
			(!strings.HasPrefix(call.CallID, "mdl_") &&
				(call.Route.Context.ResultReview == nil || !strings.HasPrefix(call.CallID, "route_"))))) {
		return nil, domain.InvalidArgument("route_model", "route model call is invalid")
	}
	if err := validateConversationRouteOutputBudget(call); err != nil {
		return nil, err
	}
	if projectCall != nil {
		if call.ProjectID == "" || call.PersonalModel || projectCall.ProjectID != call.ProjectID || projectCall.ActorID != call.OwnerID ||
			projectCall.Source != app.ModelCallRoute || projectCall.TaskID != "" || projectCall.CallID != call.CallID ||
			projectCall.ModelID != call.ModelID || projectCall.ReservedTokens != call.ReservedTokens ||
			projectCall.AccountCall.Source != call.Source || projectCall.AccountCall.OwnerID != call.OwnerID ||
			projectCall.AccountCall.ProjectID != call.ProjectID || projectCall.AccountCall.ModelID != call.ModelID ||
			projectCall.AccountCall.PersonalModel || projectCall.AccountCall.CallID != call.CallID ||
			!bytes.Equal(projectCall.AccountCall.RequestDigest, call.RequestDigest) ||
			projectCall.Usage.InputTokens < 0 || projectCall.Usage.OutputTokens < 0 ||
			projectCall.Usage.InputTokens > math.MaxInt64-projectCall.Usage.OutputTokens ||
			projectCall.Usage.InputTokens+projectCall.Usage.OutputTokens != call.ReservedTokens ||
			projectCall.Rate.Validate() != nil || projectCall.Rate.ModelID != call.ModelID || projectCall.Rate.Model != call.ProviderModel || len(projectCall.RequestDigest) != 32 {
			return nil, domain.InvalidArgument("route_model", "project route reservation is invalid")
		}
		cost, err := projectCall.Rate.EstimateTokenCost(projectCall.Usage)
		if err != nil || cost < 1 || cost != projectCall.ReservedMicros {
			return nil, domain.InvalidArgument("route_model", "project route cost is invalid")
		}
	}
	var decision *app.ConversationRouteDecision
	unresolved := false
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := lockModelLedgerOwner(ctx, tx, call.OwnerID); err != nil {
			return err
		}
		if err := lockConversationRouteClaim(ctx, tx, call.Route.Claim); err != nil {
			return err
		}
		var state, priorCall, priorModel, priorProject, dispatchOwner, priorPhase string
		var digest, result []byte
		var priorVersion time.Time
		var dispatchVersion int64
		phase := conversationRouteModelPhase(call.Route.Context)
		attempt := call.Route.Context.RouteAttempt
		if call.Route.Context.ResultReview != nil {
			attempt = 0
		}
		var priorAttempt int64
		err := tx.QueryRow(ctx, `SELECT state,call_id,model_id,request_digest,decision,model_version,COALESCE(project_id,''),dispatch_lease_owner,dispatch_lease_version,phase,attempt
FROM conversation_route_model_calls WHERE message_id=$1 AND actor_id=$2
 AND (state IN ('reserved','dispatched') OR (phase=$3 AND attempt=$4) OR (state='unknown' AND attempt=$4))
ORDER BY (state IN ('reserved','dispatched')) DESC,(phase=$3 AND attempt=$4) DESC,updated_at DESC LIMIT 1 FOR UPDATE`,
			call.Route.Claim.Message.ID, call.OwnerID, phase, attempt).
			Scan(&state, &priorCall, &priorModel, &digest, &result, &priorVersion, &priorProject, &dispatchOwner, &dispatchVersion, &priorPhase, &priorAttempt)
		if err == nil && state == "reserved" && (priorPhase != phase || priorAttempt != attempt || priorProject != call.ProjectID ||
			priorCall != call.CallID || priorModel != call.ModelID || !bytes.Equal(digest, call.RequestDigest) ||
			!priorVersion.Equal(call.ConnectionVersion)) {
			if err := releaseRouteReservationInTx(ctx, tx, call.OwnerID, call.Route.Claim.Message.ID); err != nil {
				return err
			}
			err = pgx.ErrNoRows
		}
		legacyPrior := err == nil && priorPhase == phase && priorAttempt == 0 && attempt == 0 && call.LegacyCallID != "" && priorCall == call.LegacyCallID &&
			priorProject == call.ProjectID && priorModel == call.ModelID && bytes.Equal(digest, call.LegacyDigest) &&
			priorVersion.Equal(call.ConnectionVersion)
		if legacyPrior && state == "reserved" {
			if err := releaseRouteReservationInTx(ctx, tx, call.OwnerID, call.Route.Claim.Message.ID); err != nil {
				return err
			}
			err = pgx.ErrNoRows
		}
		if err == nil {
			if priorProject != call.ProjectID {
				return domain.NewError(domain.CodeInvalidState, "route project attribution changed")
			}
			if state == "dispatched" || state == "unknown" {
				if state == "dispatched" && call.Route.Claim.LeaseVersion > dispatchVersion {
					if err := markAbandonedRouteCallUnknown(ctx, tx, call.Route.Claim.Message.ID, call.OwnerID, priorProject, priorCall); err != nil {
						return err
					}
				} else if state == "dispatched" && (call.Route.Claim.LeaseVersion != dispatchVersion || call.Route.Claim.LeaseOwner != dispatchOwner) {
					return domain.NewError(domain.CodeConflict, "route dispatch lease is inconsistent")
				}
				unresolved = true
				return nil
			}
			if err := checkModelCaller(ctx, tx, call, s.operationResultSealer.Load()); err != nil {
				return err
			}
			if legacyPrior && state == "settled" {
				var value app.ConversationRouteDecision
				if err := json.Unmarshal(result, &value); err != nil || !validStoredRouteDecision(value, call.Route.Context,
					call.Route.Claim.Input.ResponseMode == app.ConversationResponseLongForm) {
					return domain.NewError(domain.CodeInvalidState, "settled legacy route decision is invalid")
				}
				if staleAttemptZeroRouteDecision(value, call.Route.Context) {
					return domain.NewError(domain.CodeConflict, "legacy route result predates current request candidates")
				}
				decision = &value
				return nil
			}
			if state == "settled" && phase == "normal" && attempt == 0 && priorAttempt == 0 && priorPhase == phase &&
				strings.HasPrefix(call.CallID, "mdl_") && call.LegacyCallID != "" && priorCall == call.CallID &&
				priorProject == call.ProjectID && priorModel == call.ModelID && priorVersion.Equal(call.ConnectionVersion) {
				if err := checkModelCaller(ctx, tx, call, s.operationResultSealer.Load()); err != nil {
					return err
				}
				var value app.ConversationRouteDecision
				if err := json.Unmarshal(result, &value); err != nil || !validStoredRouteDecision(value, call.Route.Context,
					call.Route.Claim.Input.ResponseMode == app.ConversationResponseLongForm) {
					return domain.NewError(domain.CodeInvalidState, "settled coordinator route decision is invalid")
				}
				if staleAttemptZeroRouteDecision(value, call.Route.Context) {
					return domain.NewError(domain.CodeConflict, "legacy coordinator result predates current request candidates")
				}
				decision = &value
				return nil
			}
			if priorCall != call.CallID || priorModel != call.ModelID || !bytes.Equal(digest, call.RequestDigest) || !priorVersion.Equal(call.ConnectionVersion) {
				return domain.NewError(domain.CodeConflict, "route model context changed and requires clarification")
			}
			switch state {
			case "reserved":
				return nil
			case "settled":
				var value app.ConversationRouteDecision
				if err := json.Unmarshal(result, &value); err != nil {
					return fmt.Errorf("decode route decision: %w", err)
				}
				if !validStoredRouteDecision(value, call.Route.Context,
					call.Route.Claim.Input.ResponseMode == app.ConversationResponseLongForm) {
					return domain.NewError(domain.CodeInvalidState, "settled route decision is invalid")
				}
				decision = &value
				return nil
			default:
				return domain.NewError(domain.CodeInvalidState, "route model result is unknown and requires reconciliation")
			}
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("find route model call: %w", err)
		}
		if err := checkModelCaller(ctx, tx, call, s.operationResultSealer.Load()); err != nil {
			return err
		}
		if call.Route.Claim.Input.ResponseMode == app.ConversationResponseLongForm {
			var cancelled bool
			if err := tx.QueryRow(ctx, `SELECT cancel_requested_at IS NOT NULL FROM conversation_message_routes
WHERE message_id=$1 AND actor_id=$2 AND state='processing' AND lease_owner=$3 AND lease_version=$4 FOR UPDATE`,
				call.Route.Claim.Message.ID, call.OwnerID, call.Route.Claim.LeaseOwner, call.Route.Claim.LeaseVersion).Scan(&cancelled); err != nil {
				return domain.NewError(domain.CodeConflict, "long-form conversation route is no longer current")
			} else if cancelled {
				return domain.NewError(domain.CodeConflict, "long-form conversation reply was cancelled before dispatch")
			}
		}
		if call.ProjectID != "" && !call.PersonalModel && projectCall == nil {
			return app.ErrRouteProjectReservationRequired
		}
		if err := reserveModelCallInTx(ctx, tx, call, projectCall, s.operationResultSealer.Load()); err != nil {
			return err
		}
		args := []any{
			call.Route.Claim.Message.ID, call.Route.Claim.ServiceInstanceID, call.Route.Claim.Message.OwnerID,
			call.OwnerID, call.Route.Claim.Message.ConversationID, call.ProjectID, call.CallID,
			call.RequestDigest, call.ModelID, call.ConnectionVersion, phase, attempt,
		}
		args = append(args, routeOutputBudgetValues(call.RouteOutputBudget)...)
		_, err = tx.Exec(ctx, `INSERT INTO conversation_route_model_calls
(message_id,service_instance_id,owner_id,actor_id,conversation_id,project_id,source,call_id,request_digest,model_id,model_version,state,phase,attempt,
 budget_stage,budget_strategy_version,budget_capability_version,model_max_output_tokens,context_window_tokens,
 context_input_upper_bound_tokens,context_safety_margin_tokens,context_safe_tokens,account_safe_tokens,project_safe_tokens,
 goal_tokens,minimum_tokens,safe_tokens,send_tokens,input_reserved_tokens)
VALUES ($1,$2::uuid,$3,$4,$5,NULLIF($6,''),'route',$7,$8,$9,$10,'reserved',$11,$12,
 $13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26,$27)`, args...)
		if err != nil {
			return fmt.Errorf("reserve route model call: %w", err)
		}
		return nil
	})
	if err == nil && unresolved {
		return nil, domain.NewError(domain.CodeInvalidState, "route model result is unknown and requires reconciliation")
	}
	return decision, err
}

func validateConversationRouteOutputBudget(call app.ModelCallReservation) error {
	longForm := call.Route.Claim.Input.ResponseMode == app.ConversationResponseLongForm
	plan := call.RouteOutputBudget
	if !longForm && plan == nil {
		return nil
	}
	if !longForm || plan == nil || plan.Stage != app.ConversationResponseLongForm ||
		strings.TrimSpace(plan.StrategyVersion) == "" || len(plan.StrategyVersion) > 128 ||
		strings.TrimSpace(plan.CapabilityVersion) == "" || len(plan.CapabilityVersion) > 128 ||
		plan.ModelMaxOutputTokens < 1 || plan.ModelMaxOutputTokens > int64(app.MaxModelOutputTokens) ||
		plan.ContextWindowTokens < 1 || plan.ContextWindowTokens > int64(app.MaxModelContextWindowTokens) ||
		plan.ContextInputUpperBoundTokens < 1 || plan.ContextSafetyMarginTokens < 1 ||
		plan.GoalTokens < 1 || plan.GoalTokens > int64(app.MaxModelOutputTokens) ||
		plan.MinimumTokens < 1 || plan.MinimumTokens > int64(app.MaxModelOutputTokens) || plan.SafeTokens < 1 || plan.SendTokens < 1 ||
		plan.ContextSafeTokens < 1 || plan.AccountSafeTokens < 1 || plan.ProjectSafeTokens < 1 ||
		plan.ContextSafeTokens > int64(app.MaxModelOutputTokens) || plan.AccountSafeTokens > int64(app.MaxModelOutputTokens) ||
		plan.ProjectSafeTokens > int64(app.MaxModelOutputTokens) ||
		plan.InputReservedTokens < 1 || plan.ContextInputUpperBoundTokens >= plan.ContextWindowTokens ||
		plan.ContextSafetyMarginTokens > plan.ContextWindowTokens-plan.ContextInputUpperBoundTokens ||
		plan.ContextSafeTokens != min(plan.ModelMaxOutputTokens,
			plan.ContextWindowTokens-plan.ContextInputUpperBoundTokens-plan.ContextSafetyMarginTokens) ||
		plan.SafeTokens != min(plan.ContextSafeTokens, min(plan.AccountSafeTokens, plan.ProjectSafeTokens)) ||
		plan.MinimumTokens > plan.SendTokens || plan.SendTokens != min(plan.GoalTokens, plan.SafeTokens) ||
		plan.InputReservedTokens > math.MaxInt64/2-plan.SendTokens ||
		plan.InputReservedTokens+plan.SendTokens != call.ReservedTokens {
		return domain.InvalidArgument("route_model", "long-form output budget plan is invalid")
	}
	return nil
}

func routeOutputBudgetValues(plan *app.ConversationRouteOutputBudgetPlan) []any {
	if plan == nil {
		return []any{nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil}
	}
	return []any{plan.Stage, plan.StrategyVersion, plan.CapabilityVersion, plan.ModelMaxOutputTokens, plan.ContextWindowTokens,
		plan.ContextInputUpperBoundTokens, plan.ContextSafetyMarginTokens, plan.ContextSafeTokens, plan.AccountSafeTokens,
		plan.ProjectSafeTokens, plan.GoalTokens, plan.MinimumTokens, plan.SafeTokens, plan.SendTokens, plan.InputReservedTokens}
}

func markAbandonedRouteCallUnknown(ctx context.Context, tx pgx.Tx, messageID, actorID, projectID, callID string) error {
	var state string
	var personal bool
	if err := tx.QueryRow(ctx, `SELECT state,personal_model FROM model_call_ledger WHERE owner_id=$1 AND source='route' AND call_id=$2 FOR UPDATE`,
		actorID, callID).Scan(&state, &personal); err != nil || state != "dispatched" {
		return domain.NewError(domain.CodeInvalidState, "route model account hold is unavailable")
	}
	if projectID != "" && !personal {
		var status string
		if err := tx.QueryRow(ctx, `SELECT status FROM project_budget_ledger WHERE project_id=$1 AND source='route' AND call_id=$2 AND actor_id=$3 FOR UPDATE`,
			projectID, callID, actorID).Scan(&status); err != nil || status != "reserved" {
			return domain.NewError(domain.CodeInvalidState, "project route model hold is unavailable")
		}
		if err := markProjectModelCallUnknown(ctx, tx, projectID, actorID, string(app.ModelCallRoute), callID, ""); err != nil {
			return err
		}
	} else if _, err := tx.Exec(ctx, `UPDATE model_call_ledger SET state='unknown',settled_at=clock_timestamp()
WHERE owner_id=$1 AND source='route' AND call_id=$2 AND state='dispatched'`, actorID, callID); err != nil {
		return fmt.Errorf("hold abandoned route model usage: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE conversation_route_model_calls SET state='unknown',updated_at=clock_timestamp()
WHERE message_id=$1 AND call_id=$2 AND state='dispatched'`, messageID, callID); err != nil {
		return fmt.Errorf("hold abandoned route model result: %w", err)
	}
	return nil
}

// The caller holds the account advisory lock and the route row lock. Only a
// durable pre-dispatch reservation can be discarded; a dispatched call is
// retained for unknown-usage reconciliation.
func releaseRouteReservationInTx(ctx context.Context, tx pgx.Tx, actorID, messageID string) error {
	var state, callID, projectID string
	err := tx.QueryRow(ctx, `SELECT state,call_id,COALESCE(project_id,'') FROM conversation_route_model_calls
WHERE message_id=$1 AND actor_id=$2 AND state='reserved' FOR UPDATE`, messageID, actorID).Scan(&state, &callID, &projectID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("lock route reservation for release: %w", err)
	}
	if state != "reserved" {
		return nil
	}
	var ledgerState string
	var personal bool
	if err := tx.QueryRow(ctx, `SELECT state,personal_model FROM model_call_ledger
WHERE owner_id=$1 AND source='route' AND call_id=$2 FOR UPDATE`, actorID, callID).Scan(&ledgerState, &personal); err != nil || ledgerState != "dispatched" {
		return domain.NewError(domain.CodeInvalidState, "route model reservation is inconsistent")
	}
	if projectID != "" && !personal {
		if err := lockProjectByIDInTx(ctx, tx, projectID); err != nil {
			return err
		}
		var projectState string
		if err := tx.QueryRow(ctx, `SELECT status FROM project_budget_ledger WHERE project_id=$1 AND source='route'
AND call_id=$2 AND actor_id=$3 AND task_id IS NULL FOR UPDATE`, projectID, callID, actorID).Scan(&projectState); err != nil || projectState != "reserved" {
			return domain.NewError(domain.CodeInvalidState, "project route model reservation is inconsistent")
		}
	} else {
		var projectHold bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM project_budget_ledger WHERE actor_id=$1 AND source='route' AND call_id=$2)`,
			actorID, callID).Scan(&projectHold); err != nil || projectHold {
			return domain.NewError(domain.CodeInvalidState, "route project reservation attribution is inconsistent")
		}
	}
	if _, err := tx.Exec(ctx, `DELETE FROM conversation_route_model_calls WHERE message_id=$1 AND actor_id=$2 AND state='reserved'`, messageID, actorID); err != nil {
		return fmt.Errorf("release route model reservation: %w", err)
	}
	if projectID != "" && !personal {
		result, err := tx.Exec(ctx, `DELETE FROM project_budget_ledger WHERE project_id=$1 AND source='route' AND call_id=$2 AND actor_id=$3 AND status='reserved'`,
			projectID, callID, actorID)
		if err != nil || result.RowsAffected() != 1 {
			return domain.NewError(domain.CodeConflict, "project route reservation changed before release")
		}
	}
	result, err := tx.Exec(ctx, `DELETE FROM model_call_ledger WHERE owner_id=$1 AND source='route' AND call_id=$2 AND state='dispatched'`, actorID, callID)
	if err != nil || result.RowsAffected() != 1 {
		return domain.NewError(domain.CodeConflict, "route model reservation changed before release")
	}
	return nil
}

func expiredRouteRowsInTx(ctx context.Context, tx pgx.Tx, actorID string, includeDispatched bool) ([]string, error) {
	rows, err := tx.Query(ctx, `SELECT r.message_id FROM conversation_message_routes r
JOIN conversation_route_model_calls c ON c.message_id=r.message_id AND c.actor_id=r.actor_id
WHERE c.actor_id=$1 AND (c.state='reserved' OR ($2 AND c.state='dispatched'))
AND (r.state<>'processing' OR r.lease_expires_at IS NULL OR r.lease_expires_at<=clock_timestamp()
  OR (c.state='dispatched' AND (r.lease_version<>c.dispatch_lease_version OR r.lease_owner<>c.dispatch_lease_owner)))
ORDER BY c.created_at,c.message_id LIMIT 100 FOR UPDATE OF r SKIP LOCKED`, actorID, includeDispatched)
	if err != nil {
		return nil, fmt.Errorf("find expired route model calls: %w", err)
	}
	defer rows.Close()
	var messages []string
	for rows.Next() {
		var messageID string
		if err := rows.Scan(&messageID); err != nil {
			return nil, fmt.Errorf("read expired route model call: %w", err)
		}
		messages = append(messages, messageID)
	}
	return messages, rows.Err()
}

func releaseExpiredRouteReservationsInTx(ctx context.Context, tx pgx.Tx, actorID string) error {
	messages, err := expiredRouteRowsInTx(ctx, tx, actorID, false)
	if err != nil {
		return err
	}
	for _, messageID := range messages {
		if err := releaseRouteReservationInTx(ctx, tx, actorID, messageID); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) recoverExpiredRouteModelCalls(ctx context.Context) (int, error) {
	rows, err := s.pool.Query(ctx, `SELECT DISTINCT c.actor_id FROM conversation_route_model_calls c
JOIN conversation_message_routes r ON r.message_id=c.message_id AND r.actor_id=c.actor_id
WHERE c.state IN ('reserved','dispatched')
AND (r.state<>'processing' OR r.lease_expires_at IS NULL OR r.lease_expires_at<=clock_timestamp()
  OR (c.state='dispatched' AND (r.lease_version<>c.dispatch_lease_version OR r.lease_owner<>c.dispatch_lease_owner)))
ORDER BY c.actor_id LIMIT 100`)
	if err != nil {
		return 0, fmt.Errorf("list expired route model actors: %w", err)
	}
	var actors []string
	for rows.Next() {
		var actor string
		if err := rows.Scan(&actor); err != nil {
			rows.Close()
			return 0, fmt.Errorf("read expired route model actor: %w", err)
		}
		actors = append(actors, actor)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return 0, fmt.Errorf("iterate expired route model actors: %w", err)
	}
	marked := 0
	for _, actor := range actors {
		count := 0
		err := s.WithTx(ctx, func(tx pgx.Tx) error {
			if err := lockModelLedgerOwner(ctx, tx, actor); err != nil {
				return err
			}
			messages, err := expiredRouteRowsInTx(ctx, tx, actor, true)
			if err != nil {
				return err
			}
			for _, messageID := range messages {
				var state, callID, projectID string
				var personal bool
				err := tx.QueryRow(ctx, `SELECT c.state,c.call_id,COALESCE(c.project_id,''),l.personal_model
FROM conversation_route_model_calls c JOIN model_call_ledger l ON l.owner_id=c.actor_id AND l.source=c.source AND l.call_id=c.call_id
WHERE c.message_id=$1 AND c.actor_id=$2 AND c.state IN ('reserved','dispatched') FOR UPDATE OF c`, messageID, actor).Scan(&state, &callID, &projectID, &personal)
				if errors.Is(err, pgx.ErrNoRows) {
					continue
				}
				if err != nil {
					return fmt.Errorf("lock expired route model call: %w", err)
				}
				if state == "reserved" {
					if err := releaseRouteReservationInTx(ctx, tx, actor, messageID); err != nil {
						return err
					}
					continue
				}
				if state != "dispatched" {
					continue
				}
				if projectID != "" && !personal {
					if err := lockProjectByIDInTx(ctx, tx, projectID); err != nil {
						return err
					}
				}
				if err := markAbandonedRouteCallUnknown(ctx, tx, messageID, actor, projectID, callID); err != nil {
					return err
				}
				count++
			}
			return nil
		})
		if err != nil {
			return marked, err
		}
		marked += count
	}
	return marked, nil
}

func (s *Store) BeginConversationRouteModelCall(ctx context.Context, call app.ModelCallReservation) error {
	if call.Source != app.ModelCallRoute || call.Route == nil || call.OwnerID != call.Route.Claim.Message.ActorID ||
		call.ProjectID != call.Route.Claim.Input.ProjectID {
		return domain.InvalidArgument("route_model", "route model call is invalid")
	}
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := lockModelLedgerOwner(ctx, tx, call.OwnerID); err != nil {
			return err
		}
		if err := checkModelCaller(ctx, tx, call, s.operationResultSealer.Load()); err != nil {
			return err
		}
		if call.Route.Claim.Input.ResponseMode == app.ConversationResponseLongForm {
			var cancelled bool
			if err := tx.QueryRow(ctx, `SELECT cancel_requested_at IS NOT NULL FROM conversation_message_routes
WHERE message_id=$1 AND actor_id=$2 AND state='processing' AND lease_owner=$3 AND lease_version=$4 FOR UPDATE`,
				call.Route.Claim.Message.ID, call.OwnerID, call.Route.Claim.LeaseOwner, call.Route.Claim.LeaseVersion).Scan(&cancelled); err != nil {
				return domain.NewError(domain.CodeConflict, "long-form conversation route is no longer current")
			} else if cancelled {
				return domain.NewError(domain.CodeConflict, "long-form conversation reply was cancelled before dispatch")
			}
		}
		var state, modelID string
		var digest []byte
		var version time.Time
		err := tx.QueryRow(ctx, `SELECT state,model_id,request_digest,model_version FROM conversation_route_model_calls
WHERE message_id=$1 AND actor_id=$2 AND call_id=$3 FOR UPDATE`, call.Route.Claim.Message.ID, call.OwnerID, call.CallID).
			Scan(&state, &modelID, &digest, &version)
		if err != nil || state != "reserved" || modelID != call.ModelID || !bytes.Equal(digest, call.RequestDigest) || !version.Equal(call.ConnectionVersion) {
			return domain.NewError(domain.CodeConflict, "route model call is no longer awaiting dispatch")
		}
		var ledgerState, ledgerModel string
		var ledgerDigest []byte
		var ledgerPersonal bool
		err = tx.QueryRow(ctx, `SELECT state,model_id,request_digest,personal_model FROM model_call_ledger
WHERE owner_id=$1 AND source='route' AND call_id=$2 FOR UPDATE`, call.OwnerID, call.CallID).
			Scan(&ledgerState, &ledgerModel, &ledgerDigest, &ledgerPersonal)
		if err != nil || ledgerState != "dispatched" || ledgerModel != call.ModelID || !bytes.Equal(ledgerDigest, call.RequestDigest) || ledgerPersonal != call.PersonalModel {
			return domain.NewError(domain.CodeInvalidState, "route model account reservation is unavailable")
		}
		if call.ProjectID != "" && !call.PersonalModel {
			var reserved bool
			err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM project_budget_ledger WHERE project_id=$1 AND source='route'
 AND call_id=$2 AND actor_id=$3 AND model_id=$4 AND task_id IS NULL AND status='reserved')`,
				call.ProjectID, call.CallID, call.OwnerID, call.ModelID).Scan(&reserved)
			if err != nil || !reserved {
				return domain.NewError(domain.CodeInvalidState, "project route model budget is unavailable")
			}
		}
		result, err := tx.Exec(ctx, `UPDATE conversation_route_model_calls SET state='dispatched',dispatch_lease_owner=$4,
dispatch_lease_version=$5,updated_at=clock_timestamp() WHERE message_id=$1 AND actor_id=$2 AND call_id=$3 AND state='reserved'`,
			call.Route.Claim.Message.ID, call.OwnerID, call.CallID, call.Route.Claim.LeaseOwner, call.Route.Claim.LeaseVersion)
		if err != nil {
			return fmt.Errorf("begin route model dispatch: %w", err)
		}
		if result.RowsAffected() != 1 {
			return domain.NewError(domain.CodeConflict, "route model call was already dispatched")
		}
		return nil
	})
	if err == nil {
		return nil
	}
	// A failed Begin is safe to release only if the same lease still owns a
	// durable reserved record. A concurrent successful dispatch wins the lock
	// and leaves the record untouched.
	releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	releaseErr := s.WithTx(releaseCtx, func(tx pgx.Tx) error {
		if err := lockModelLedgerOwner(releaseCtx, tx, call.OwnerID); err != nil {
			return err
		}
		var messageID string
		lookupErr := tx.QueryRow(releaseCtx, `SELECT r.message_id FROM conversation_message_routes r
JOIN conversation_route_model_calls c ON c.message_id=r.message_id AND c.actor_id=r.actor_id
WHERE r.message_id=$1 AND r.actor_id=$2 AND r.lease_owner=$3 AND r.lease_version=$4
 AND c.call_id=$5 AND c.request_digest=$6 AND c.state='reserved' FOR UPDATE OF r`,
			call.Route.Claim.Message.ID, call.OwnerID, call.Route.Claim.LeaseOwner, call.Route.Claim.LeaseVersion,
			call.CallID, call.RequestDigest).Scan(&messageID)
		if errors.Is(lookupErr, pgx.ErrNoRows) {
			return nil
		}
		if lookupErr != nil {
			return fmt.Errorf("find failed route reservation: %w", lookupErr)
		}
		return releaseRouteReservationInTx(releaseCtx, tx, call.OwnerID, messageID)
	})
	if releaseErr != nil {
		return fmt.Errorf("%w; release undispatched route reservation: %w", err, releaseErr)
	}
	return err
}

// Settlement locks the route record and both applicable ledgers together. The
// durable decision is committed only with its exact usage, even if the original
// worker's lease expired after dispatch.
func (s *Store) SettleConversationRouteModelCall(ctx context.Context, call app.ModelCallReservation, decision *app.ConversationRouteDecision, usage app.ModelUsage, unknown bool) error {
	if call.Source != app.ModelCallRoute || call.Route == nil || !domain.ValidUserID(call.OwnerID) ||
		(!unknown && (decision == nil || !validStoredRouteDecision(*decision, call.Route.Context,
			call.Route.Claim.Input.ResponseMode == app.ConversationResponseLongForm) || !usage.Known || usage.InputTokens < 0 || usage.OutputTokens < 0 ||
			usage.InputTokens > math.MaxInt64-usage.OutputTokens)) {
		return domain.InvalidArgument("route_model", "route model settlement is invalid")
	}
	var encoded []byte
	var err error
	if !unknown {
		encoded, err = json.Marshal(decision)
		if err != nil {
			return domain.InvalidArgument("route_model", "route model decision is invalid")
		}
	}
	overBudget := false
	err = s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := lockModelLedgerOwner(ctx, tx, call.OwnerID); err != nil {
			return err
		}
		if !call.PersonalModel {
			if _, _, err := lockPlatformModelBudget(ctx, tx, call.OwnerID); err != nil {
				return err
			}
		}
		if call.ProjectID != "" && !call.PersonalModel {
			if err := lockProjectByIDInTx(ctx, tx, call.ProjectID); err != nil {
				return err
			}
		}
		var state, projectID, serviceID, ownerID, conversationID, modelID string
		var storedDigest, storedDecision []byte
		err := tx.QueryRow(ctx, `SELECT state,request_digest,decision,COALESCE(project_id,''),service_instance_id::text,owner_id,conversation_id,model_id FROM conversation_route_model_calls
WHERE message_id=$1 AND actor_id=$2 AND call_id=$3 FOR UPDATE`, call.Route.Claim.Message.ID, call.OwnerID, call.CallID).
			Scan(&state, &storedDigest, &storedDecision, &projectID, &serviceID, &ownerID, &conversationID, &modelID)
		if err != nil || !bytes.Equal(storedDigest, call.RequestDigest) || projectID != call.ProjectID || modelID != call.ModelID ||
			serviceID != call.Route.Claim.ServiceInstanceID || ownerID != call.Route.Claim.Message.OwnerID || conversationID != call.Route.Claim.Message.ConversationID {
			return domain.NewError(domain.CodeInvalidState, "route model call is unavailable")
		}
		if state == "settled" && !unknown {
			var prior app.ConversationRouteDecision
			var input, output int64
			var ledgerState string
			if json.Unmarshal(storedDecision, &prior) == nil && reflect.DeepEqual(prior, *decision) &&
				tx.QueryRow(ctx, `SELECT state,input_tokens,output_tokens FROM model_call_ledger WHERE owner_id=$1 AND source='route' AND call_id=$2`,
					call.OwnerID, call.CallID).Scan(&ledgerState, &input, &output) == nil && ledgerState == "settled" && input == usage.InputTokens && output == usage.OutputTokens {
				return nil
			}
			return domain.NewError(domain.CodeIdempotencyConflict, "route model settlement was already recorded differently")
		}
		if state == "unknown" && unknown {
			return nil
		}
		if state != "dispatched" && (state != "unknown" || unknown) {
			return domain.NewError(domain.CodeConflict, "route model call is not awaiting settlement")
		}
		var accountState string
		var reserved int64
		var personal bool
		var accountDigest []byte
		err = tx.QueryRow(ctx, `SELECT state,reserved_tokens,personal_model,request_digest FROM model_call_ledger
WHERE owner_id=$1 AND source='route' AND call_id=$2 FOR UPDATE`, call.OwnerID, call.CallID).
			Scan(&accountState, &reserved, &personal, &accountDigest)
		if err != nil || (state == "dispatched" && accountState != "dispatched") || (state == "unknown" && accountState != "unknown") ||
			personal != call.PersonalModel || !bytes.Equal(accountDigest, call.RequestDigest) {
			return domain.NewError(domain.CodeInvalidState, "route model account ledger is unavailable")
		}
		if !unknown && !personal && usage.InputTokens+usage.OutputTokens > reserved {
			unknown = true
			overBudget = true
		}
		var cost int64
		if call.ProjectID != "" && !personal {
			var status, modelID, currency, provider, rateModel string
			var version, inputRate, outputRate, reservedInput, reservedOutput, reservedCost int64
			err = tx.QueryRow(ctx, `SELECT status,model_id,currency,rate_provider,rate_model,rate_version,
input_micros_per_million,output_micros_per_million,reserved_input_tokens,reserved_output_tokens,reserved_micros
FROM project_budget_ledger WHERE project_id=$1 AND source='route' AND call_id=$2 AND actor_id=$3 AND task_id IS NULL FOR UPDATE`,
				call.ProjectID, call.CallID, call.OwnerID).Scan(&status, &modelID, &currency, &provider, &rateModel, &version,
				&inputRate, &outputRate, &reservedInput, &reservedOutput, &reservedCost)
			if err != nil || (state == "dispatched" && status != "reserved") || (state == "unknown" && status != "unknown") || modelID != call.ModelID {
				return domain.NewError(domain.CodeInvalidState, "project route model ledger is unavailable")
			}
			if !unknown {
				rate := project.RateSnapshot{Provider: provider, ModelID: modelID, Model: rateModel, Currency: currency,
					Version: version, InputMicrosPerMillion: inputRate, OutputMicrosPerMillion: outputRate}
				cost, err = rate.EstimateTokenCost(project.Usage{InputTokens: usage.InputTokens, OutputTokens: usage.OutputTokens})
				if err != nil || usage.InputTokens+usage.OutputTokens == 0 || usage.InputTokens > reservedInput ||
					usage.OutputTokens > reservedOutput || cost > reservedCost {
					unknown = true
					overBudget = true
				}
			}
		}
		if unknown {
			if call.ProjectID != "" && !personal {
				if err := markProjectModelCallUnknown(ctx, tx, call.ProjectID, call.OwnerID, string(app.ModelCallRoute), call.CallID, ""); err != nil {
					return err
				}
			} else if _, err := tx.Exec(ctx, `UPDATE model_call_ledger SET state='unknown',settled_at=clock_timestamp()
WHERE owner_id=$1 AND source='route' AND call_id=$2 AND state='dispatched'`, call.OwnerID, call.CallID); err != nil {
				return fmt.Errorf("hold unknown route model usage: %w", err)
			}
			if _, err := tx.Exec(ctx, `UPDATE conversation_route_model_calls SET state='unknown',updated_at=clock_timestamp()
WHERE message_id=$1 AND call_id=$2 AND state='dispatched'`, call.Route.Claim.Message.ID, call.CallID); err != nil {
				return fmt.Errorf("hold unknown route model result: %w", err)
			}
			return nil
		}
		if _, err := tx.Exec(ctx, `UPDATE model_call_ledger SET state='settled',input_tokens=$3,output_tokens=$4,settled_at=clock_timestamp()
WHERE owner_id=$1 AND source='route' AND call_id=$2 AND state IN ('dispatched','unknown')`, call.OwnerID, call.CallID, usage.InputTokens, usage.OutputTokens); err != nil {
			return fmt.Errorf("settle route account model usage: %w", err)
		}
		if call.ProjectID != "" && !personal {
			if _, err := tx.Exec(ctx, `UPDATE project_budget_ledger SET status='settled',actual_input_tokens=$3,actual_output_tokens=$4,
actual_micros=$5,settled_at=clock_timestamp() WHERE project_id=$1 AND source='route' AND call_id=$2 AND status IN ('reserved','unknown')`,
				call.ProjectID, call.CallID, usage.InputTokens, usage.OutputTokens, cost); err != nil {
				return fmt.Errorf("settle route project model usage: %w", err)
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE conversation_route_model_calls SET state='settled',decision=$2::jsonb,updated_at=clock_timestamp()
WHERE message_id=$1 AND call_id=$3 AND state IN ('dispatched','unknown')`, call.Route.Claim.Message.ID, encoded, call.CallID); err != nil {
			return fmt.Errorf("save route model decision: %w", err)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if overBudget {
		return domain.NewError(domain.CodeQuotaExceeded, "route model usage exceeded its reservation")
	}
	return nil
}

func validStoredRouteDecision(value app.ConversationRouteDecision, context app.ConversationRouteContext, longReplyMode ...bool) bool {
	allowLongReply := len(longReplyMode) == 1 && longReplyMode[0]
	if !app.ValidConversationRouteModelOutput(value.ModelOutput) ||
		!app.ValidConversationRouteFileDeliveryIntent(value.Action, value.FileDeliveryIntent) ||
		(value.AcceptancePlan != "" && (value.Action != app.ConversationRouteNew || !app.ValidConversationRouteAcceptancePlan(value.AcceptancePlan))) ||
		(value.TaskTitle != "" && (value.Action != app.ConversationRouteNew || !app.ValidConversationRouteTaskTitle(value.TaskTitle))) ||
		!app.ValidConversationRouteAgentToolProfile(value, context) ||
		!app.ValidConversationRouteInvalidOutputCategory(value.InvalidOutputCategory) ||
		(!value.InvalidOutput && value.InvalidOutputCategory != "") {
		return false
	}
	if value.Cancelled {
		return false
	}
	if allowLongReply {
		if !value.LongReply || value.ModelOutput != "" || value.FileDeliveryIntent != "" || value.Acknowledge || value.ExplicitNew ||
			value.TaskID != "" || value.TargetMessageID != "" || value.ExpectedRevision != 0 || len(value.DependencyTaskIDs) != 0 ||
			len(value.AggregateMessageIDs) != 0 || value.ToolName != "" || value.ToolArguments != "" || value.InvalidOutput || value.AgentToolProfile != "" {
			return false
		}
		switch value.Action {
		case app.ConversationRouteReply:
			return value.Question == "" && app.ValidConversationLongReply(value.Reply)
		case app.ConversationRouteClarify:
			return !value.Partial && value.Reply == "" && value.Question != "" && utf8.ValidString(value.Question) &&
				!strings.ContainsRune(value.Question, '\x00') && utf8.RuneCountInString(value.Question) <= 200
		default:
			return false
		}
	}
	if value.LongReply || value.Partial {
		return false
	}
	if value.InvalidOutput {
		return value.Action == app.ConversationRouteClarify && value.TaskID == "" && value.TargetMessageID == "" &&
			!value.Acknowledge && !value.ExplicitNew && value.ExpectedRevision == 0 && value.Reply == "" && len(value.DependencyTaskIDs) == 0 &&
			len(value.AggregateMessageIDs) == 0 &&
			value.Question != "" && utf8.ValidString(value.Question) && utf8.RuneCountInString(value.Question) <= 200 &&
			app.ValidConversationRouteInvalidOutputCategory(value.InvalidOutputCategory)
	}
	switch value.Action {
	case app.ConversationRouteNew:
		return value.TaskID == "" && value.TargetMessageID == "" &&
			value.ExpectedRevision == 0 && value.Question == "" && value.Reply == "" &&
			(!value.ExplicitNew || len(value.AggregateMessageIDs) == 0) &&
			app.ValidConversationRouteDependencyIDs(value.DependencyTaskIDs, context.Candidates) &&
			app.ValidConversationRouteAggregateIDs(value.AggregateMessageIDs, context.AggregationCandidates)
	case app.ConversationRouteJoin:
		return value.TaskID == "" && value.TargetMessageID != "" && !value.ExplicitNew && value.ExpectedRevision == 0 &&
			value.Question == "" && value.Reply == "" && len(value.DependencyTaskIDs) == 0 &&
			len(value.AggregateMessageIDs) == 0 &&
			app.ValidConversationRouteJoinTarget(value.TargetMessageID, context.RequestCandidates)
	case app.ConversationRouteReply:
		return !value.Acknowledge && value.TaskID == "" && value.TargetMessageID == "" && !value.ExplicitNew && value.ExpectedRevision == 0 && value.Question == "" && len(value.DependencyTaskIDs) == 0 &&
			len(value.AggregateMessageIDs) == 0 &&
			(context.ResultReview != nil && app.ValidConversationResultReviewReply(value.Reply) ||
				context.ResultReview == nil && app.ValidConversationRouteReply(value.Reply))
	case app.ConversationRouteTool:
		return !value.Acknowledge && value.TaskID == "" && value.TargetMessageID == "" && !value.ExplicitNew && value.ExpectedRevision == 0 &&
			value.Question == "" && value.Reply == "" && len(value.DependencyTaskIDs) == 0 && len(value.AggregateMessageIDs) == 0 &&
			app.ConversationRouteDirectToolContextEligible(context) &&
			!app.ConversationRouteDirectToolRequiresTask(value.ToolName, json.RawMessage(value.ToolArguments)) &&
			app.ValidConversationRouteDirectToolCall(value.ToolName, json.RawMessage(value.ToolArguments))
	case app.ConversationRouteClarify:
		return !value.Acknowledge && value.TaskID == "" && value.TargetMessageID == "" && !value.ExplicitNew && value.ExpectedRevision == 0 && value.Reply == "" && len(value.DependencyTaskIDs) == 0 &&
			len(value.AggregateMessageIDs) == 0 && value.Question != "" &&
			utf8.ValidString(value.Question) && utf8.RuneCountInString(value.Question) <= 200
	case app.ConversationRouteStopAll:
		return app.ValidConversationRouteStopDecision(context, value)
	case app.ConversationRouteSteer:
		if value.Acknowledge || value.TaskID == "" || value.TargetMessageID != "" || value.ExplicitNew || value.Question != "" ||
			value.Reply != "" || value.ExpectedRevision < 0 || len(value.DependencyTaskIDs) != 0 || len(value.AggregateMessageIDs) != 0 ||
			!app.ValidConversationRouteSteerTarget(value.TaskID, context) {
			return false
		}
		for _, candidate := range context.Candidates {
			if candidate.TaskID == value.TaskID && candidate.Revision == value.ExpectedRevision {
				return true
			}
		}
	case app.ConversationRouteUpdate, app.ConversationRouteStatus, app.ConversationRouteStop:
		if value.Action == app.ConversationRouteStop && !app.ValidConversationRouteStopDecision(context, value) {
			return false
		}
		if value.Action != app.ConversationRouteUpdate && value.Acknowledge || value.ExplicitNew || value.Question != "" ||
			value.Reply != "" || len(value.DependencyTaskIDs) != 0 || len(value.AggregateMessageIDs) != 0 {
			return false
		}
		if value.Action == app.ConversationRouteStop && value.TargetMessageID != "" {
			return value.TaskID == "" && value.ExpectedRevision == 0 &&
				app.ValidConversationRoutePendingRootStop(value.TargetMessageID, context.RequestCandidates)
		}
		if value.TargetMessageID != "" {
			return false
		}
		for _, candidate := range context.Candidates {
			if candidate.TaskID == value.TaskID && candidate.Revision == value.ExpectedRevision {
				return true
			}
		}
	}
	return false
}

func staleAttemptZeroRouteDecision(value app.ConversationRouteDecision, context app.ConversationRouteContext) bool {
	if value.Action != app.ConversationRouteNew && value.Action != app.ConversationRouteReply {
		return false
	}
	for _, candidate := range context.RequestCandidates {
		if app.ValidConversationRouteJoinTarget(candidate.MessageID, context.RequestCandidates) {
			return true
		}
	}
	return false
}

func (s *Store) RecoverConversationCoordinatorModelOutput(ctx context.Context, fence app.ConversationRouteModelFence) (app.ModelResponse, error) {
	claim := fence.Claim
	value := fence.Context
	if ctx == nil || !domain.ValidModelConnectionID(value.ModelID) || value.ActorID != claim.Message.ActorID ||
		value.ReferenceTaskID != claim.Input.ReferenceTaskID {
		return app.ModelResponse{}, domain.InvalidArgument("route_context", "coordinator model recovery fence is invalid")
	}
	var output string
	stopReason := "stop"
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := checkConversationRouteModelFence(ctx, tx, fence, value.ModelID, s.operationResultSealer.Load()); err != nil {
			return err
		}
		var state, modelID string
		var encoded []byte
		attempt := value.RouteAttempt
		if value.ResultReview != nil {
			attempt = 0
		}
		err := tx.QueryRow(ctx, `SELECT state,model_id,decision FROM conversation_route_model_calls
WHERE message_id=$1 AND actor_id=$2 AND phase=$3 AND attempt=$4`, claim.Message.ID, claim.Message.ActorID,
			conversationRouteModelPhase(value), attempt).Scan(&state, &modelID, &encoded)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeNotFound, "coordinator model result is unavailable")
		}
		if err != nil {
			return fmt.Errorf("read settled coordinator model result: %w", err)
		}
		var decision app.ConversationRouteDecision
		if state != "settled" || modelID != value.ModelID || json.Unmarshal(encoded, &decision) != nil ||
			!validStoredRouteDecision(decision, value, fence.Claim.Input.ResponseMode == app.ConversationResponseLongForm) {
			return domain.NewError(domain.CodeInvalidState, "coordinator model result is not safely recoverable")
		}
		if decision.InvalidOutput {
			stopReason = "invalid_response"
			if decision.InvalidOutputCategory == "model_content_filtered" {
				stopReason = "content_filter"
			}
		}
		if attempt == 0 && staleAttemptZeroRouteDecision(decision, value) {
			return domain.NewError(domain.CodeConflict, "legacy coordinator result predates current request candidates")
		}
		output = decision.ModelOutput
		if output == "" {
			if decision.InvalidOutput {
				output = "INVALID_MODEL_OUTPUT"
			} else {
				fallback, err := json.Marshal(struct {
					Action   app.ConversationRouteAction `json:"action"`
					TaskID   string                      `json:"task_id"`
					Question string                      `json:"question"`
					Reply    string                      `json:"reply,omitempty"`
				}{decision.Action, decision.TaskID, decision.Question, decision.Reply})
				if err != nil {
					return fmt.Errorf("encode settled coordinator model result: %w", err)
				}
				output = string(fallback)
			}
		}
		if !app.ValidConversationRouteModelOutput(output) || output == "" {
			return domain.NewError(domain.CodeInvalidState, "coordinator model result is invalid")
		}
		return nil
	})
	if err != nil {
		return app.ModelResponse{}, err
	}
	return app.ModelResponse{Text: output, StopReason: stopReason, Usage: app.ModelUsage{Known: true}}, nil
}
