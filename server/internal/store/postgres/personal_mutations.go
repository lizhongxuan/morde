package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/personal"

	"github.com/jackc/pgx/v5"
)

func (s *Store) ApplyPersonalMutation(ctx context.Context, principal identity.Principal, mutation personal.Mutation) (personal.MutationReceipt, error) {
	if principal.UserID != mutation.OwnerID {
		return personal.MutationReceipt{}, domain.NewError(domain.CodeForbidden, "personal mutation owner is not authorized")
	}
	if principal.Kind != identity.KindSession && principal.Kind != identity.KindClient {
		return personal.MutationReceipt{}, domain.NewError(domain.CodeUnauthenticated, "authentication required")
	}
	if err := personal.ValidateMutation(mutation); err != nil {
		return personal.MutationReceipt{}, err
	}
	expectedHash, err := personal.HashMutationContent(mutation)
	if err != nil {
		return personal.MutationReceipt{}, err
	}
	if len(mutation.RequestHash) != 32 || !bytes.Equal(mutation.RequestHash, expectedHash) {
		return personal.MutationReceipt{}, domain.InvalidArgument("request_hash", "personal mutation hash is invalid")
	}
	var receipt personal.MutationReceipt
	err = s.WithTx(ctx, func(tx pgx.Tx) error {
		var applyErr error
		receipt, applyErr = applyPersonalMutationInTx(ctx, tx, principal, mutation, "", "")
		return applyErr
	})
	if err != nil {
		return personal.MutationReceipt{}, err
	}
	return receipt, nil
}

// applyPersonalMutationInTx lets attachment commit combine a library-item
// reference, its version/change event, and this minimal idempotency receipt
// with the committed upload in one PostgreSQL transaction.
func applyPersonalMutationInTx(ctx context.Context, tx pgx.Tx, principal identity.Principal, mutation personal.Mutation,
	allowedNewAttachmentID, sourceTaskID string) (personal.MutationReceipt, error) {
	if principal.UserID != mutation.OwnerID {
		return personal.MutationReceipt{}, domain.NewError(domain.CodeForbidden, "personal mutation owner is not authorized")
	}
	if principal.Kind != identity.KindSession && principal.Kind != identity.KindClient {
		return personal.MutationReceipt{}, domain.NewError(domain.CodeUnauthenticated, "authentication required")
	}
	if err := personal.ValidateMutation(mutation); err != nil {
		return personal.MutationReceipt{}, err
	}
	expectedHash, err := personal.HashMutationContent(mutation)
	if err != nil {
		return personal.MutationReceipt{}, err
	}
	if len(mutation.RequestHash) != 32 || !bytes.Equal(mutation.RequestHash, expectedHash) {
		return personal.MutationReceipt{}, domain.InvalidArgument("request_hash", "personal mutation hash is invalid")
	}
	if err := authorizePersonalMutationInTx(ctx, tx, principal); err != nil {
		return personal.MutationReceipt{}, err
	}
	instanceID, err := personalServiceInstanceIDInTx(ctx, tx)
	if err != nil {
		return personal.MutationReceipt{}, err
	}
	if replay, found, err := loadPersonalMutationReceipt(ctx, tx, instanceID, mutation); err != nil {
		return personal.MutationReceipt{}, err
	} else if found {
		return replay, nil
	}
	candidateID, sourceMemoryID, allBoundRules := personalRuleRevocationTarget(mutation)
	if candidateID != "" || sourceMemoryID != "" || allBoundRules {
		if err := lockSchedulePersonalRuleOwner(ctx, tx, mutation.OwnerID); err != nil {
			return personal.MutationReceipt{}, err
		}
	}
	revokedSchedules, err := lockSchedulesForPersonalRuleRevocation(ctx, tx, mutation.OwnerID, mutation)
	if err != nil {
		return personal.MutationReceipt{}, err
	}
	if _, err := lockAccountChangeCounter(ctx, tx, instanceID, mutation.OwnerID); err != nil {
		return personal.MutationReceipt{}, err
	}
	if replay, found, err := loadPersonalMutationReceipt(ctx, tx, instanceID, mutation); err != nil {
		return personal.MutationReceipt{}, err
	} else if found {
		return replay, nil
	}
	var storedObjectID string
	var previousObjectBytes int64
	var previousBody []byte
	var previousObjectUpdatedAt time.Time
	objectErr := tx.QueryRow(ctx, `SELECT object_id, COALESCE(octet_length(body::text),0), COALESCE(body::text,''), updated_at FROM personal_objects
WHERE service_instance_id=$1::uuid AND owner_id=$2 AND object_type=$3 AND object_id=$4 FOR UPDATE`,
		instanceID, mutation.OwnerID, mutation.ObjectType, mutation.ObjectID).Scan(&storedObjectID, &previousObjectBytes, &previousBody, &previousObjectUpdatedAt)
	objectExists := objectErr == nil
	if objectErr != nil && !errors.Is(objectErr, pgx.ErrNoRows) {
		return personal.MutationReceipt{}, fmt.Errorf("lock personal object: %w", objectErr)
	}
	var currentRevision int64
	var deleted bool
	versionErr := tx.QueryRow(ctx, `SELECT revision, is_deleted FROM account_object_versions
WHERE service_instance_id=$1::uuid AND owner_id=$2 AND object_type=$3 AND object_id=$4 FOR UPDATE`,
		instanceID, mutation.OwnerID, mutation.ObjectType, mutation.ObjectID).Scan(&currentRevision, &deleted)
	versionExists := versionErr == nil
	if versionErr != nil && !errors.Is(versionErr, pgx.ErrNoRows) {
		return personal.MutationReceipt{}, fmt.Errorf("read personal object version: %w", versionErr)
	}
	if (objectExists && !versionExists) || (versionExists && !deleted && !objectExists) {
		return personal.MutationReceipt{}, domain.NewError(domain.CodeInternal, "personal object and version index are inconsistent")
	}
	if deleted {
		return personal.MutationReceipt{}, personalRevisionConflict(mutation.BaseRevision, currentRevision, true)
	}
	if (objectExists && currentRevision != mutation.BaseRevision) || (!objectExists && mutation.BaseRevision != 0) {
		return personal.MutationReceipt{}, personalRevisionConflict(mutation.BaseRevision, currentRevision, false)
	}
	if !objectExists && mutation.Delete {
		return personal.MutationReceipt{}, domain.NewError(domain.CodeNotFound, "personal object not found")
	}
	if mutation.ObjectType == personal.ObjectTypeRuleCandidate && !mutation.Delete {
		if err := validatePersonalRuleCandidateMutationInTx(ctx, tx, instanceID, mutation, objectExists, previousBody); err != nil {
			return personal.MutationReceipt{}, err
		}
	}
	if mutation.ObjectType == personal.ObjectTypeSkillCandidate {
		if err := validatePersonalSkillCandidateMutationInTx(ctx, tx, instanceID, mutation, objectExists, previousBody); err != nil {
			return personal.MutationReceipt{}, err
		}
	}
	if mutation.Delete && mutation.ObjectType == personal.ObjectTypeMemory {
		var previousMemory struct {
			Content string `json:"content"`
		}
		if err := json.Unmarshal(previousBody, &previousMemory); err != nil || strings.TrimSpace(previousMemory.Content) == "" {
			return personal.MutationReceipt{}, domain.NewError(domain.CodeInternal, "stored personal memory content is invalid")
		}
		if err := suppressPersonalHistoryForDeletedMemoryInTx(ctx, tx, instanceID, mutation.OwnerID, previousMemory.Content); err != nil {
			return personal.MutationReceipt{}, err
		}
	}
	if mutation.ObjectType == personal.ObjectTypeGoal && !mutation.Delete {
		if err := validatePersonalGoalMaterialOwnershipInTx(ctx, tx, instanceID, mutation.OwnerID, mutation.Body); err != nil {
			return personal.MutationReceipt{}, err
		}
	}
	if err := validatePersonalAttachmentReferenceInTx(ctx, tx, instanceID, mutation.OwnerID, mutation, allowedNewAttachmentID); err != nil {
		return personal.MutationReceipt{}, err
	}
	if err := revokePersonalRuleSchedulesInTx(ctx, tx, mutation.OwnerID, revokedSchedules, mutation); err != nil {
		return personal.MutationReceipt{}, err
	}
	previousAttachmentBytes, err := personalAttachmentUsageBytesInTx(ctx, tx, instanceID, mutation.OwnerID)
	if err != nil {
		return personal.MutationReceipt{}, err
	}
	var memoryHistoryDelta int64
	if mutation.ObjectType == personal.ObjectTypeMemory {
		if mutation.Delete {
			var purgedHistoryBytes int64
			purgedHistoryBytes, err = purgePersonalMemoryHistoryBodiesInTx(ctx, tx, instanceID, mutation.OwnerID, mutation.ObjectID)
			memoryHistoryDelta = -purgedHistoryBytes
		} else if objectExists {
			memoryHistoryDelta, err = storePersonalMemoryRevisionInTx(ctx, tx, instanceID, mutation.OwnerID, mutation.ObjectID,
				currentRevision, previousBody, previousObjectUpdatedAt)
		}
		if err != nil {
			return personal.MutationReceipt{}, err
		}
	}
	if mutation.Delete {
		if _, err := tx.Exec(ctx, `UPDATE personal_objects SET body=NULL, updated_at=clock_timestamp()
WHERE service_instance_id=$1::uuid AND owner_id=$2 AND object_type=$3 AND object_id=$4`,
			instanceID, mutation.OwnerID, mutation.ObjectType, mutation.ObjectID); err != nil {
			return personal.MutationReceipt{}, fmt.Errorf("delete personal object content: %w", err)
		}
	} else if objectExists {
		if _, err := tx.Exec(ctx, `UPDATE personal_objects SET body=$5::jsonb, updated_at=clock_timestamp()
WHERE service_instance_id=$1::uuid AND owner_id=$2 AND object_type=$3 AND object_id=$4`,
			instanceID, mutation.OwnerID, mutation.ObjectType, mutation.ObjectID, string(mutation.Body)); err != nil {
			return personal.MutationReceipt{}, fmt.Errorf("update personal object: %w", err)
		}
	} else {
		if _, err := tx.Exec(ctx, `INSERT INTO personal_objects
(service_instance_id, owner_id, object_type, object_id, body)
VALUES ($1::uuid,$2,$3,$4,$5::jsonb)`,
			instanceID, mutation.OwnerID, mutation.ObjectType, mutation.ObjectID, string(mutation.Body)); err != nil {
			return personal.MutationReceipt{}, fmt.Errorf("create personal object: %w", err)
		}
	}
	var nextObjectBytes int64
	if err := tx.QueryRow(ctx, `SELECT COALESCE(octet_length(body::text),0) FROM personal_objects
WHERE service_instance_id=$1::uuid AND owner_id=$2 AND object_type=$3 AND object_id=$4`,
		instanceID, mutation.OwnerID, mutation.ObjectType, mutation.ObjectID).Scan(&nextObjectBytes); err != nil {
		return personal.MutationReceipt{}, fmt.Errorf("measure personal object content: %w", err)
	}
	nextAttachmentBytes, err := personalAttachmentUsageBytesInTx(ctx, tx, instanceID, mutation.OwnerID)
	if err != nil {
		return personal.MutationReceipt{}, err
	}
	objectDelta, attachmentDelta := nextObjectBytes-previousObjectBytes, nextAttachmentBytes-previousAttachmentBytes
	usageDelta, ok := addPersonalQuotaBytes(objectDelta, attachmentDelta)
	if !ok {
		return personal.MutationReceipt{}, domain.NewError(domain.CodeInternal, "personal data usage delta overflowed")
	}
	usageDelta, ok = addPersonalQuotaBytes(usageDelta, memoryHistoryDelta)
	if !ok {
		return personal.MutationReceipt{}, domain.NewError(domain.CodeInternal, "personal data usage delta overflowed")
	}
	if err := applyPersonalObjectUsageDeltaInTx(ctx, tx, instanceID, mutation.OwnerID, usageDelta); err != nil {
		return personal.MutationReceipt{}, err
	}
	operation := "upsert"
	if mutation.Delete {
		operation = "delete"
	}
	if err := recordAccountObjectChanges(ctx, tx, accountObjectChange{
		OwnerID: mutation.OwnerID, ObjectType: mutation.ObjectType, ObjectID: mutation.ObjectID,
		Operation: operation, MutationID: mutation.MutationID,
	}); err != nil {
		return personal.MutationReceipt{}, err
	}
	if mutation.ObjectType == personal.ObjectTypeMemory && objectExists {
		if err := invalidateAllPersonalConversationSummariesInTx(ctx, tx, mutation.OwnerID); err != nil {
			return personal.MutationReceipt{}, err
		}
	}
	if mutation.ObjectType == personal.ObjectTypeSkillSetting && mutation.ObjectID == "builtin_memory" {
		memoryDisabled := mutation.Delete
		if !mutation.Delete {
			var setting struct {
				Enabled bool `json:"enabled"`
			}
			memoryDisabled = json.Unmarshal(mutation.Body, &setting) == nil && !setting.Enabled
		}
		if memoryDisabled {
			if err := invalidateAllPersonalConversationSummariesInTx(ctx, tx, mutation.OwnerID); err != nil {
				return personal.MutationReceipt{}, err
			}
		}
	}
	var receipt personal.MutationReceipt
	if err := tx.QueryRow(ctx, `SELECT revision FROM account_object_versions
WHERE service_instance_id=$1::uuid AND owner_id=$2 AND object_type=$3 AND object_id=$4`,
		instanceID, mutation.OwnerID, mutation.ObjectType, mutation.ObjectID).Scan(&receipt.ResultRevision); err != nil {
		return personal.MutationReceipt{}, fmt.Errorf("read personal object revision: %w", err)
	}
	if mutation.ObjectType == personal.ObjectTypeGoal && objectExists && !mutation.Delete {
		if err := enqueueGoalNotificationEventsInTx(ctx, tx, instanceID, principal, mutation.OwnerID, mutation.ObjectID, receipt.ResultRevision, previousBody, mutation.Body); err != nil {
			return personal.MutationReceipt{}, err
		}
	}
	if err := tx.QueryRow(ctx, `SELECT last_sequence FROM account_change_counters
WHERE service_instance_id=$1::uuid AND owner_id=$2`, instanceID, mutation.OwnerID).Scan(&receipt.AccountChangeSequence); err != nil {
		return personal.MutationReceipt{}, fmt.Errorf("read personal account change sequence: %w", err)
	}
	receipt.ObjectType, receipt.ObjectID = mutation.ObjectType, mutation.ObjectID
	if _, err := tx.Exec(ctx, `INSERT INTO personal_mutation_receipts
(service_instance_id, owner_id, mutation_id, request_hash, object_type, object_id, result_revision, change_sequence)
VALUES ($1::uuid,$2,$3,$4,$5,$6,$7,$8)`, instanceID, mutation.OwnerID, mutation.MutationID,
		mutation.RequestHash, mutation.ObjectType, mutation.ObjectID, receipt.ResultRevision, receipt.AccountChangeSequence); err != nil {
		return personal.MutationReceipt{}, fmt.Errorf("write personal mutation receipt: %w", err)
	}
	if mutation.ObjectType == personal.ObjectTypeMemory && !mutation.Delete {
		if err := recordPersonalMemorySourcesInTx(ctx, tx, instanceID, mutation, receipt.ResultRevision, sourceTaskID); err != nil {
			return personal.MutationReceipt{}, err
		}
	}
	return receipt, nil
}

func validatePersonalRuleCandidateMutationInTx(ctx context.Context, tx pgx.Tx, instanceID string,
	mutation personal.Mutation, objectExists bool, previousBody []byte) error {
	var next personal.RuleCandidateBody
	if err := json.Unmarshal(mutation.Body, &next); err != nil {
		return domain.NewError(domain.CodeInvalidArgument, "personal rule candidate is invalid")
	}
	if !objectExists {
		if next.Status != personal.RuleCandidatePending {
			return domain.NewError(domain.CodeForbidden, "a rule candidate must be reviewed before activation")
		}
	} else {
		var previous personal.RuleCandidateBody
		if err := json.Unmarshal(previousBody, &previous); err != nil ||
			personal.ValidateObjectBody(personal.ObjectTypeRuleCandidate, mutation.ObjectID, previousBody) != nil {
			return domain.NewError(domain.CodeInternal, "stored personal rule candidate is invalid")
		}
		if previous.Status == personal.RuleCandidateActive {
			return domain.NewError(domain.CodeConflict, "an active rule must be removed and proposed again before it can change")
		}
		unchanged := next.Scope == previous.Scope && next.SourceMemoryID == previous.SourceMemoryID &&
			next.SourceMemoryRevision == previous.SourceMemoryRevision
		switch previous.Status {
		case personal.RuleCandidatePending:
			if next.Status == personal.RuleCandidateActive {
				return domain.NewError(domain.CodeForbidden, "a rule candidate must pass source validation before explicit activation")
			}
			if next.Status != personal.RuleCandidatePending && next.Status != personal.RuleCandidateValidated {
				return domain.NewError(domain.CodeForbidden, "a rule candidate cannot skip source validation")
			}
			if next.Status == personal.RuleCandidateValidated && !unchanged {
				return domain.NewError(domain.CodeConflict, "validate the unchanged rule candidate")
			}
		case personal.RuleCandidateValidated:
			if !unchanged {
				return domain.NewError(domain.CodeConflict, "a validated rule cannot change before activation; delete and propose it again")
			}
			if next.Status != personal.RuleCandidateValidated && next.Status != personal.RuleCandidateActive {
				return domain.NewError(domain.CodeForbidden, "a validated rule can only be explicitly activated")
			}
		default:
			return domain.NewError(domain.CodeConflict, "personal rule candidate state is invalid")
		}
	}

	var sourceBody []byte
	if err := tx.QueryRow(ctx, `SELECT COALESCE(body::text,'') FROM personal_objects
WHERE service_instance_id=$1::uuid AND owner_id=$2 AND object_type=$3 AND object_id=$4 FOR SHARE`,
		instanceID, mutation.OwnerID, personal.ObjectTypeMemory, next.SourceMemoryID).Scan(&sourceBody); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeConflict, "the source memory is no longer available; create a new rule candidate")
		}
		return fmt.Errorf("read personal rule candidate source memory: %w", err)
	}
	var sourceRevision int64
	var sourceDeleted bool
	err := tx.QueryRow(ctx, `SELECT revision,is_deleted FROM account_object_versions
WHERE service_instance_id=$1::uuid AND owner_id=$2 AND object_type=$3 AND object_id=$4 FOR SHARE`,
		instanceID, mutation.OwnerID, personal.ObjectTypeMemory, next.SourceMemoryID).Scan(&sourceRevision, &sourceDeleted)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && (sourceDeleted || sourceRevision != next.SourceMemoryRevision) {
		return domain.NewError(domain.CodeConflict, "the source memory changed or is no longer available; create a new rule candidate")
	}
	if err != nil {
		return fmt.Errorf("check personal rule candidate source revision: %w", err)
	}
	if personal.ValidateObjectBody(personal.ObjectTypeMemory, next.SourceMemoryID, sourceBody) != nil {
		return domain.NewError(domain.CodeInternal, "stored rule candidate source memory is invalid")
	}
	return nil
}

func validatePersonalSkillCandidateMutationInTx(ctx context.Context, tx pgx.Tx, instanceID string,
	mutation personal.Mutation, objectExists bool, previousBody []byte) error {
	var previous *personal.SkillCandidateBody
	if objectExists {
		var value personal.SkillCandidateBody
		if err := json.Unmarshal(previousBody, &value); err != nil ||
			personal.ValidateObjectBody(personal.ObjectTypeSkillCandidate, mutation.ObjectID, previousBody) != nil {
			return domain.NewError(domain.CodeInternal, "stored personal skill candidate is invalid")
		}
		previous = &value
	}
	if mutation.Delete {
		if previous == nil {
			return domain.NewError(domain.CodeInternal, "deleted personal skill candidate is unavailable")
		}
		if previous.Source != nil {
			if !personal.ValidSkillCandidateSource(*previous.Source) {
				return domain.NewError(domain.CodeInternal, "stored task experience source is invalid")
			}
			source := previous.Source
			if _, err := tx.Exec(ctx, `UPDATE task_experience_shadow s SET state='revoked',version=s.version+1
FROM tasks t
WHERE t.id=s.task_id AND t.owner_id=$1 AND t.initiator_id=$1 AND t.conversation_id=$2 AND t.project_id IS NULL
  AND s.task_id=$3 AND s.message_id=$4 AND s.claim_id=$5 AND s.task_revision=$6 AND s.result_sequence=$7
  AND s.result_sha256=$8 AND s.version=$9 AND s.state='active'`,
				mutation.OwnerID, source.ConversationID, source.TaskID, source.MessageID, source.ClaimID,
				source.TaskRevision, source.ResultSequence, source.ResultSHA256, source.ShadowVersion); err != nil {
				return fmt.Errorf("revoke task experience source with skill candidate: %w", err)
			}
		}
		return nil
	}
	var next personal.SkillCandidateBody
	if err := json.Unmarshal(mutation.Body, &next); err != nil ||
		personal.ValidateObjectBody(personal.ObjectTypeSkillCandidate, mutation.ObjectID, mutation.Body) != nil {
		return domain.NewError(domain.CodeInvalidArgument, "personal skill candidate is invalid")
	}
	if (next.Source == nil) != !mutation.TaskExperienceSourceVerified {
		return domain.NewError(domain.CodeForbidden, "task experience source identity is not authorized")
	}
	if next.Source != nil && !personal.ValidSkillCandidateSource(*next.Source) {
		return domain.NewError(domain.CodeInvalidArgument, "task experience source identity is invalid")
	}
	if !objectExists {
		if next.Status != personal.SkillCandidatePending {
			return domain.NewError(domain.CodeForbidden, "a skill candidate must pass validation and explicit approval before activation")
		}
		var count int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM account_object_versions
WHERE service_instance_id=$1::uuid AND owner_id=$2 AND object_type=$3 AND NOT is_deleted`,
			instanceID, mutation.OwnerID, personal.ObjectTypeSkillCandidate).Scan(&count); err != nil {
			return fmt.Errorf("count personal skill candidates: %w", err)
		}
		if count >= personal.MaxSkillCandidateCount {
			return domain.NewError(domain.CodeQuotaExceeded, "personal skill candidate limit is reached")
		}
		return validatePersonalSkillCandidateSourceInTx(ctx, tx, mutation, nil, &next)
	}
	if previous == nil {
		return domain.NewError(domain.CodeInternal, "stored personal skill candidate is unavailable")
	}
	if previous.Source != nil && (next.Source == nil || *next.Source != *previous.Source) {
		return domain.NewError(domain.CodeForbidden, "Task source identity cannot be changed or removed")
	}
	if previous.Source == nil && next.Source != nil {
		return domain.NewError(domain.CodeForbidden, "Task source identity can only be set by the task candidate action")
	}
	contentChanged := next.Scope != previous.Scope || next.Name != previous.Name ||
		next.Description != previous.Description || next.Content != previous.Content
	disabling := previous.Status == personal.SkillCandidateActive && next.Status == personal.SkillCandidatePending &&
		previous.Source != nil && !contentChanged && next.Source != nil && *next.Source == *previous.Source
	if previous.Status == personal.SkillCandidateActive && !disabling {
		return domain.NewError(domain.CodeConflict, "an active skill can only be disabled without changing its content")
	}
	if disabling {
		return validatePersonalSkillCandidateSourceInTx(ctx, tx, mutation, previous, &next)
	}
	switch previous.Status {
	case personal.SkillCandidatePending:
		if contentChanged && next.Status != personal.SkillCandidatePending {
			return domain.NewError(domain.CodeConflict, "validate the current unchanged skill candidate")
		}
		if next.Status != personal.SkillCandidatePending && next.Status != personal.SkillCandidateValidated {
			return domain.NewError(domain.CodeForbidden, "a skill candidate cannot skip validation")
		}
	case personal.SkillCandidateValidated:
		if contentChanged {
			return domain.NewError(domain.CodeConflict, "a validated skill cannot change before activation; delete and propose it again")
		}
		if next.Status != personal.SkillCandidateValidated && next.Status != personal.SkillCandidateActive {
			return domain.NewError(domain.CodeForbidden, "a validated skill can only be explicitly activated")
		}
	default:
		return domain.NewError(domain.CodeConflict, "personal skill candidate state is invalid")
	}
	return validatePersonalSkillCandidateSourceInTx(ctx, tx, mutation, previous, &next)
}

func validatePersonalSkillCandidateSourceInTx(ctx context.Context, tx pgx.Tx, mutation personal.Mutation,
	previous, next *personal.SkillCandidateBody) error {
	if next == nil || next.Source == nil {
		return nil
	}
	if !mutation.TaskExperienceSourceVerified {
		return domain.NewError(domain.CodeForbidden, "task experience source identity is not authorized")
	}
	disabling := previous != nil && previous.Status == personal.SkillCandidateActive &&
		next.Status == personal.SkillCandidatePending && previous.Source != nil && *previous.Source == *next.Source &&
		previous.Scope == next.Scope && previous.Name == next.Name && previous.Description == next.Description && previous.Content == next.Content
	if disabling {
		return nil
	}
	source := next.Source
	var taskID string
	err := tx.QueryRow(ctx, `SELECT s.task_id
FROM task_experience_shadow s
JOIN tasks t ON t.id=s.task_id
JOIN conversations c ON c.id=t.conversation_id AND c.owner_id=t.owner_id AND c.archived_at IS NULL
JOIN task_validation_reviews review ON review.task_id=t.id AND review.owner_id=t.owner_id
  AND review.task_revision=$4 AND review.result_event_sequence=$7 AND review.result_sha256=decode($8,'hex')
  AND review.state='reviewed' AND review.validation_state='PASS'
JOIN task_events result_event ON result_event.task_id=t.id AND result_event.sequence=$7
  AND result_event.task_revision=$4 AND result_event.event_type='task.result' AND result_event.result_content_sha256=review.result_sha256
WHERE t.id=$1 AND t.owner_id=$2 AND t.initiator_id=$2 AND t.conversation_id=$3 AND t.project_id IS NULL
  AND t.status='completed' AND t.current_revision=$4 AND t.desired_revision=$4
  AND sha256(convert_to(t.result,'UTF8'))=review.result_sha256
  AND EXISTS (
    SELECT 1 FROM jsonb_array_elements(CASE
      WHEN jsonb_typeof(result_event.payload->'validation_evidence'->'claims')='array'
        THEN result_event.payload->'validation_evidence'->'claims' ELSE '[]'::jsonb END) claim
    WHERE claim->>'claim_id'=$6 AND claim->>'source_location_state'='mapped'
      AND jsonb_array_length(CASE WHEN jsonb_typeof(claim->'source_location_ids')='array' THEN claim->'source_location_ids' ELSE '[]'::jsonb END)>0
      AND jsonb_array_length(CASE WHEN jsonb_typeof(claim->'evidence_refs')='array' THEN claim->'evidence_refs' ELSE '[]'::jsonb END)>0
  )
  AND s.task_id=$1 AND s.message_id=$5 AND s.claim_id=$6 AND s.task_revision=$4
  AND s.result_sequence=$7 AND s.result_sha256=$8
  AND s.version=$9 AND s.state='active' AND s.expires_at>clock_timestamp()
FOR SHARE OF s`, source.TaskID, mutation.OwnerID, source.ConversationID, source.TaskRevision,
		source.MessageID, source.ClaimID, source.ResultSequence, source.ResultSHA256, source.ShadowVersion).Scan(&taskID)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.NewError(domain.CodeConflict, "task experience source is no longer current")
	}
	if err != nil {
		return fmt.Errorf("verify task experience source in personal mutation: %w", err)
	}
	return nil
}

func suppressPersonalHistoryForDeletedMemoryInTx(ctx context.Context, tx pgx.Tx, serviceInstanceID, ownerID, content string) error {
	type suppressedSource struct {
		messageID string
		sequence  int64
	}
	rows, err := tx.Query(ctx, `WITH suppressed AS (
 INSERT INTO personal_history_suppressions (service_instance_id, owner_id, message_id)
 SELECT $1::uuid, $2, messages.id
FROM conversation_messages messages
JOIN conversations conversations ON conversations.id=messages.conversation_id AND conversations.owner_id=messages.owner_id
WHERE messages.owner_id=$2 AND conversations.project_id IS NULL AND position($3 IN messages.content)>0
	ON CONFLICT (service_instance_id, owner_id, message_id) DO NOTHING
	RETURNING message_id
)
SELECT suppressed.message_id,messages.sequence FROM suppressed
JOIN conversation_messages messages ON messages.id=suppressed.message_id ORDER BY messages.sequence`, serviceInstanceID, ownerID, content)
	if err != nil {
		return fmt.Errorf("suppress deleted personal memory history: %w", err)
	}
	var sources []suppressedSource
	for rows.Next() {
		var source suppressedSource
		if err := rows.Scan(&source.messageID, &source.sequence); err != nil {
			rows.Close()
			return fmt.Errorf("read suppressed personal history source: %w", err)
		}
		sources = append(sources, source)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("iterate suppressed personal history sources: %w", err)
	}
	rows.Close()
	for _, source := range sources {
		if _, err := invalidateConversationSummarySourcesInTx(ctx, tx, app.ConversationSummarySourceInvalidation{
			OwnerID: ownerID, Kind: app.ConversationSummarySourceMessage, ID: source.messageID,
			Sequence: source.sequence, Reason: "source_suppressed",
		}); err != nil {
			return err
		}
	}
	return nil
}

func recordPersonalMemorySourcesInTx(ctx context.Context, tx pgx.Tx, instanceID string, mutation personal.Mutation,
	revision int64, sourceTaskID string) error {
	if sourceTaskID == "" {
		_, err := tx.Exec(ctx, `INSERT INTO personal_memory_sources
(service_instance_id,owner_id,object_id,object_revision,source_order,mutation_id,source_kind,source_id,source_sha256)
VALUES ($1::uuid,$2,$3,$4,1,$5,'mutation_receipt',$5,$6)`, instanceID, mutation.OwnerID, mutation.ObjectID,
			revision, mutation.MutationID, mutation.RequestHash)
		if err != nil {
			return fmt.Errorf("record direct personal memory mutation source: %w", err)
		}
		return nil
	}
	if !domain.ValidTaskID(sourceTaskID) {
		return domain.InvalidArgument("task_id", "personal memory source Task is invalid")
	}
	rows, err := tx.Query(ctx, `SELECT message.id,message.conversation_id,message.sequence,
sha256(convert_to(message.content,'UTF8'))
FROM tasks task
JOIN conversation_messages message ON message.task_id=task.id AND message.owner_id=task.owner_id
 AND message.conversation_id=task.conversation_id AND message.actor_id=task.initiator_id
WHERE task.id=$1 AND task.owner_id=$2 AND task.initiator_id=$2 AND task.project_id IS NULL AND task.status='running'
 AND message.role='user' AND message.delivery_status='applied'
 AND message.source_kind NOT IN ('history_import','legacy_instant','task_result_review')
 AND NOT EXISTS (SELECT 1 FROM task_revision_intents revision WHERE revision.message_id=message.id AND revision.task_id=task.id)
ORDER BY message.sequence`, sourceTaskID, mutation.OwnerID)
	if err != nil {
		return fmt.Errorf("read authorized Task messages for personal memory source: %w", err)
	}
	type source struct {
		messageID      string
		conversationID string
		sequence       int64
		digest         []byte
	}
	var sources []source
	for rows.Next() {
		var value source
		if err := rows.Scan(&value.messageID, &value.conversationID, &value.sequence, &value.digest); err != nil {
			rows.Close()
			return fmt.Errorf("scan personal memory source message: %w", err)
		}
		sources = append(sources, value)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("iterate personal memory source messages: %w", err)
	}
	rows.Close()
	if len(sources) == 0 {
		return domain.NewError(domain.CodeInvalidState, "personal memory write has no verified user message source")
	}
	for index, source := range sources {
		_, err := tx.Exec(ctx, `INSERT INTO personal_memory_sources
(service_instance_id,owner_id,object_id,object_revision,source_order,mutation_id,source_kind,source_id,source_task_id,
 source_conversation_id,source_sequence,source_sha256)
VALUES ($1::uuid,$2,$3,$4,$5,$6,'conversation_message',$7,$8,$9,$10,$11)`, instanceID, mutation.OwnerID,
			mutation.ObjectID, revision, index+1, mutation.MutationID, source.messageID, sourceTaskID,
			source.conversationID, source.sequence, source.digest)
		if err != nil {
			return fmt.Errorf("record personal memory Task source: %w", err)
		}
	}
	return nil
}

func validatePersonalGoalMaterialOwnershipInTx(ctx context.Context, tx pgx.Tx, instanceID, ownerID string, body []byte) error {
	var value struct {
		RelatedMaterialIDs []string `json:"related_material_ids"`
	}
	if err := json.Unmarshal(body, &value); err != nil {
		return domain.InvalidArgument("body", "goal body is invalid")
	}
	if len(value.RelatedMaterialIDs) == 0 {
		return nil
	}
	var owned int64
	if err := tx.QueryRow(ctx, `SELECT count(*)
FROM unnest($3::text[]) AS materials(material_id)
JOIN personal_objects p ON p.service_instance_id=$1::uuid AND p.owner_id=$2
	AND p.object_type='library_item' AND p.object_id=materials.material_id AND p.body IS NOT NULL
JOIN account_object_versions v ON v.service_instance_id=p.service_instance_id AND v.owner_id=p.owner_id
  AND v.object_type=p.object_type AND v.object_id=p.object_id AND NOT v.is_deleted`,
		instanceID, ownerID, value.RelatedMaterialIDs).Scan(&owned); err != nil {
		return fmt.Errorf("check goal material ownership: %w", err)
	}
	if owned != int64(len(value.RelatedMaterialIDs)) {
		return domain.InvalidArgument("body.related_material_ids", "goal materials must be available to this account")
	}
	return nil
}

func loadPersonalMutationReceipt(ctx context.Context, tx pgx.Tx, instanceID string, mutation personal.Mutation) (personal.MutationReceipt, bool, error) {
	var receipt personal.MutationReceipt
	var storedHash []byte
	err := tx.QueryRow(ctx, `SELECT request_hash, object_type, object_id, result_revision, change_sequence
FROM personal_mutation_receipts WHERE service_instance_id=$1::uuid AND owner_id=$2 AND mutation_id=$3 FOR SHARE`,
		instanceID, mutation.OwnerID, mutation.MutationID).Scan(
		&storedHash, &receipt.ObjectType, &receipt.ObjectID, &receipt.ResultRevision, &receipt.AccountChangeSequence)
	if errors.Is(err, pgx.ErrNoRows) {
		return personal.MutationReceipt{}, false, nil
	}
	if err != nil {
		return personal.MutationReceipt{}, false, fmt.Errorf("load personal mutation receipt: %w", err)
	}
	if !bytes.Equal(storedHash, mutation.RequestHash) || receipt.ObjectType != mutation.ObjectType || receipt.ObjectID != mutation.ObjectID {
		return personal.MutationReceipt{}, false, domain.NewError(domain.CodeIdempotencyConflict, "mutation id was used for a different request")
	}
	if receipt.ResultRevision < 1 || receipt.AccountChangeSequence < 1 {
		return personal.MutationReceipt{}, false, domain.NewError(domain.CodeInternal, "personal mutation receipt is incomplete")
	}
	receipt.Replay = true
	return receipt, true, nil
}

func personalRevisionConflict(baseRevision, currentRevision int64, deleted bool) *domain.Error {
	err := domain.NewError(domain.CodeConflict, "personal object revision changed")
	err.Details["reason"] = "personal_object_revision_changed"
	err.Details["base_revision"] = baseRevision
	err.Details["current_revision"] = currentRevision
	err.Details["deleted"] = deleted
	return err
}

func authorizePersonalMutationInTx(ctx context.Context, tx pgx.Tx, principal identity.Principal) error {
	var userID string
	err := tx.QueryRow(ctx, `SELECT id FROM users WHERE id=$1 AND status='approved' FOR SHARE`, principal.UserID).Scan(&userID)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.NewError(domain.CodeUnauthenticated, "authentication required")
	}
	if err != nil {
		return fmt.Errorf("recheck personal mutation account: %w", err)
	}
	if principal.ClientInstallationID != "" {
		if !domain.ValidClientInstallationID(principal.ClientInstallationID) {
			return domain.NewError(domain.CodeUnauthenticated, "authentication required")
		}
		var installationID string
		err := tx.QueryRow(ctx, `SELECT id FROM client_installations
WHERE id=$1 AND owner_id=$2 AND revoked_at IS NULL
AND (expires_at IS NULL OR expires_at > clock_timestamp()) FOR SHARE`,
			principal.ClientInstallationID, principal.UserID).Scan(&installationID)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeUnauthenticated, "authentication required")
		}
		if err != nil {
			return fmt.Errorf("recheck personal mutation installation: %w", err)
		}
	}
	if !domain.ValidTokenID(principal.TokenID) {
		return domain.NewError(domain.CodeUnauthenticated, "authentication required")
	}
	var tokenID string
	err = tx.QueryRow(ctx, `SELECT id FROM tokens WHERE id=$1 AND owner_id=$2 AND kind=$3
AND revoked_at IS NULL AND expires_at > clock_timestamp()
AND COALESCE(client_installation_id,'')=$4 FOR SHARE`,
		principal.TokenID, principal.UserID, string(principal.Kind), principal.ClientInstallationID).Scan(&tokenID)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.NewError(domain.CodeUnauthenticated, "authentication required")
	}
	if err != nil {
		return fmt.Errorf("recheck personal mutation credential: %w", err)
	}
	return nil
}

func validatePersonalAttachmentReferenceInTx(ctx context.Context, tx pgx.Tx, instanceID, ownerID string, mutation personal.Mutation, allowedNewAttachmentID string) error {
	if mutation.Delete || mutation.ObjectType != personal.ObjectTypeLibraryItem {
		return nil
	}
	var body struct {
		AttachmentID string `json:"attachment_id"`
	}
	if err := json.Unmarshal(mutation.Body, &body); err != nil {
		return domain.InvalidArgument("body", "personal object body is invalid")
	}
	if body.AttachmentID == "" || body.AttachmentID == allowedNewAttachmentID {
		return nil
	}
	tag, err := tx.Exec(ctx, `UPDATE personal_attachment_uploads SET orphaned_at=NULL,updated_at=clock_timestamp()
WHERE service_instance_id=$1::uuid AND owner_id=$2 AND attachment_id=$3 AND state='committed'
  AND content_deleted_at IS NULL`, instanceID, ownerID, body.AttachmentID)
	if err != nil {
		return fmt.Errorf("validate personal attachment reference: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return domain.NewError(domain.CodeNotFound, "personal attachment not found")
	}
	return nil
}

func personalAttachmentUsageBytesInTx(ctx context.Context, tx pgx.Tx, instanceID, ownerID string) (int64, error) {
	var usedBytes int64
	err := tx.QueryRow(ctx, `SELECT COALESCE(SUM(attachment.size_bytes),0)::bigint
FROM (
  SELECT DISTINCT upload.attachment_id, upload.size_bytes
  FROM personal_objects object
  JOIN personal_attachment_uploads upload
    ON upload.service_instance_id=object.service_instance_id AND upload.owner_id=object.owner_id
   AND upload.attachment_id=object.body->>'attachment_id' AND upload.state='committed'
  WHERE object.service_instance_id=$1::uuid AND object.owner_id=$2 AND object.body IS NOT NULL
) AS attachment`, instanceID, ownerID).Scan(&usedBytes)
	if err != nil {
		return 0, fmt.Errorf("measure personal attachment usage: %w", err)
	}
	if usedBytes < 0 {
		return 0, domain.NewError(domain.CodeInternal, "personal attachment usage is invalid")
	}
	return usedBytes, nil
}
