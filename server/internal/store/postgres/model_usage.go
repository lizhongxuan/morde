package postgres

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/host"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/project"
	"morde/server/internal/domain/schedule"
	"morde/server/internal/store/postgres/sqlcgen"
)

func (s *Store) ReserveModelCall(ctx context.Context, request app.ModelCallReservation) error {
	if request.Source == app.ModelCallRoute || !domain.ValidUserID(request.OwnerID) || !domain.ValidModelConnectionID(request.ModelID) || len(request.RequestDigest) != 32 ||
		request.ReservedTokens <= 0 || request.ProviderModel == "" || len(request.ProviderModel) > 256 ||
		len(request.CallID) < 8 || len(request.CallID) > 128 || (request.Source == app.ModelCallCompaction) != (request.Summary != nil) ||
		(request.Source == app.ModelCallReview) != (request.Review != nil) || request.Source == app.ModelCallReview && !validReviewModelCallReservation(request) ||
		(request.Source == app.ModelCallTerminalDelivery) != (request.TerminalDelivery != nil) ||
		request.Source == app.ModelCallTerminalDelivery && !validTaskTerminalDeliveryModelCallReservation(request) {
		return domain.InvalidArgument("model_call", "invalid model reservation")
	}
	return s.WithTx(ctx, func(tx pgx.Tx) error {
		return reserveModelCallInTx(ctx, tx, request, nil, s.operationResultSealer.Load())
	})
}

func lockModelLedgerOwner(ctx context.Context, tx pgx.Tx, ownerID string) error {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('morde:model-ledger:' || $1,0))`, ownerID); err != nil {
		return fmt.Errorf("lock model ledger owner: %w", err)
	}
	return nil
}

func lockPlatformModelBudget(ctx context.Context, tx pgx.Tx, ownerID string) (int64, int32, error) {
	var limit int64
	var maxConcurrent int32
	if err := tx.QueryRow(ctx, `SELECT token_limit,max_concurrent FROM model_account_budgets WHERE owner_id=$1 FOR UPDATE`, ownerID).Scan(&limit, &maxConcurrent); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, 0, domain.NewError(domain.CodeQuotaExceeded, "model budget is not configured")
		}
		return 0, 0, fmt.Errorf("lock model budget: %w", err)
	}
	return limit, maxConcurrent, nil
}

func modelCallIsPersonal(ctx context.Context, tx pgx.Tx, ownerID string, source app.ModelCallSource, callID string) (bool, error) {
	var personal bool
	err := tx.QueryRow(ctx, `SELECT personal_model FROM model_call_ledger WHERE owner_id=$1 AND source=$2 AND call_id=$3`,
		ownerID, string(source), callID).Scan(&personal)
	if err != nil {
		return false, storeError("find model call", "model call", err)
	}
	return personal, nil
}

// reserveModelCallInTx records every call; only platform models reserve platform budgets.
func reserveModelCallInTx(ctx context.Context, tx pgx.Tx, request app.ModelCallReservation, projectReservation *app.ProjectModelReservation, sealers ...*app.Sealer) error {
	return reserveModelCallInTxWithState(ctx, tx, request, projectReservation, "dispatched", sealers...)
}

func reserveModelCallInTxWithState(ctx context.Context, tx pgx.Tx, request app.ModelCallReservation,
	projectReservation *app.ProjectModelReservation, initialState string, sealers ...*app.Sealer) error {
	if initialState != "prepared" && initialState != "dispatched" {
		return domain.NewError(domain.CodeInvalidState, "model call reservation state is invalid")
	}
	if request.InteractiveModelCallReserve < 0 || request.InteractiveModelCallReserve > app.MaxInteractiveModelCallReserve {
		return domain.InvalidArgument("model_concurrency_reserve", "interactive model call reserve is invalid")
	}
	if err := lockModelLedgerOwner(ctx, tx, request.OwnerID); err != nil {
		return err
	}
	if err := releaseExpiredRouteReservationsInTx(ctx, tx, request.OwnerID); err != nil {
		return err
	}
	var limit int64
	var maxConcurrent int32
	if !request.PersonalModel {
		var err error
		limit, maxConcurrent, err = lockPlatformModelBudget(ctx, tx, request.OwnerID)
		if err != nil {
			return err
		}
	}
	if projectReservation != nil {
		if request.PersonalModel || !project.ValidID(request.ProjectID) || projectReservation.ProjectID != request.ProjectID {
			return domain.NewError(domain.CodeInvalidState, "project model budget reservation is required")
		}
		// Keep the account -> project/membership -> Task -> work-item budget order
		// shared with adaptive Task budget preparation. Locking the project after
		// the Task or work-item row could deadlock against a budget preparation.
		if _, _, err := lockProjectForActorInTx(ctx, tx, request.OwnerID, request.ProjectID, project.RoleMember, false); err != nil {
			return err
		}
	}
	if err := lockTaskModelDispatchPrivacyInTx(ctx, tx, request); err != nil {
		return err
	}
	allowScheduledRecovery := initialState == "prepared"
	if err := checkModelCallerWithScheduledRecovery(ctx, tx, request, allowScheduledRecovery, sealers...); err != nil {
		return err
	}
	if request.Source == app.ModelCallTask && request.Task != nil && request.Task.RecoveryCallID != "" {
		if err := verifyTaskModelRecoveryReservation(ctx, tx, request, allowScheduledRecovery); err != nil {
			return err
		}
	}
	var taskProjectID string
	var err error
	switch request.Source {
	case app.ModelCallTask:
		if request.Task == nil {
			return domain.NewError(domain.CodeUnauthenticated, "task model authorization is unavailable")
		}
		if err := tx.QueryRow(ctx, `SELECT COALESCE(project_id,'') FROM tasks WHERE id=$1 AND owner_id=$2 AND initiator_id=$3`,
			request.Task.TaskID, request.Task.OwnerID, request.Task.InitiatorID).Scan(&taskProjectID); err != nil {
			return domain.NewError(domain.CodeUnauthenticated, "task model project scope is unavailable")
		}
	case app.ModelCallReview:
		taskProjectID, err = checkTaskValidationReviewModelFence(ctx, tx, *request.Review)
		if err != nil {
			return err
		}
	case app.ModelCallTerminalDelivery:
		var current bool
		taskProjectID, current, err = checkTaskTerminalDeliveryModelFenceInTx(ctx, tx, *request.TerminalDelivery)
		if err != nil {
			return err
		}
		if !current {
			return domain.NewError(domain.CodeConflict, "terminal delivery model claim is no longer current")
		}
	}
	if (request.Source == app.ModelCallTask || request.Source == app.ModelCallReview || request.Source == app.ModelCallTerminalDelivery) && request.ProjectID != taskProjectID {
		return domain.NewError(domain.CodeUnauthenticated, "Task model project scope is unavailable")
	}
	projectID := request.ProjectID
	if projectID != "" && (!project.ValidID(projectID) || (!request.PersonalModel && (projectReservation == nil || projectReservation.ProjectID != projectID)) ||
		(request.PersonalModel && (projectReservation != nil || (request.Source != app.ModelCallTask && request.Source != app.ModelCallReview && request.Source != app.ModelCallTerminalDelivery &&
			request.Source != app.ModelCallRoute && request.Source != app.ModelCallCompaction)))) {
		return domain.NewError(domain.CodeInvalidState, "project model budget reservation is required")
	}
	if projectID == "" && projectReservation != nil {
		return domain.NewError(domain.CodeUnauthenticated, "project model Task attribution is unavailable")
	}
	var priorDigest []byte
	err = tx.QueryRow(ctx, `SELECT request_digest FROM model_call_ledger WHERE owner_id=$1 AND source=$2 AND call_id=$3`,
		request.OwnerID, string(request.Source), request.CallID).Scan(&priorDigest)
	if err == nil {
		if !bytes.Equal(priorDigest, request.RequestDigest) {
			return domain.NewError(domain.CodeIdempotencyConflict, "model call key was used with different content")
		}
		if request.Source == app.ModelCallTerminalDelivery {
			var state, modelID, providerModel, taskID string
			var deliveryID int64
			var reservedTokens int64
			var personalModel bool
			var dispatchStarted bool
			if err := tx.QueryRow(ctx, `SELECT state,model_id,provider_model,COALESCE(task_id,''),reserved_tokens,
personal_model,terminal_delivery_id,terminal_delivery_dispatch_started
FROM model_call_ledger WHERE owner_id=$1 AND source='terminal_delivery' AND call_id=$2 FOR UPDATE`,
				request.OwnerID, request.CallID).Scan(&state, &modelID, &providerModel, &taskID, &reservedTokens,
				&personalModel, &deliveryID, &dispatchStarted); err != nil {
				return fmt.Errorf("read terminal delivery model reservation: %w", err)
			}
			if state == "dispatched" && modelID == request.ModelID && providerModel == request.ProviderModel &&
				taskID == request.TerminalDelivery.TaskID && reservedTokens == request.ReservedTokens &&
				personalModel == request.PersonalModel && deliveryID == request.TerminalDelivery.DeliveryID && !dispatchStarted {
				if projectReservation != nil {
					var projectDigest []byte
					var projectState, actorID, projectTaskID, projectModelID string
					var rateProvider, rateModel, currency string
					var rateVersion, inputRate, outputRate, reservedInput, reservedOutput, reservedMicros int64
					if err := tx.QueryRow(ctx, `SELECT request_digest,status,actor_id,COALESCE(task_id,''),model_id,
rate_provider,rate_model,rate_version,currency,input_micros_per_million,output_micros_per_million,
reserved_input_tokens,reserved_output_tokens,reserved_micros FROM project_budget_ledger
WHERE project_id=$1 AND source='terminal_delivery' AND call_id=$2 FOR UPDATE`,
						projectReservation.ProjectID, request.CallID).Scan(&projectDigest, &projectState, &actorID, &projectTaskID,
						&projectModelID, &rateProvider, &rateModel, &rateVersion, &currency, &inputRate, &outputRate,
						&reservedInput, &reservedOutput, &reservedMicros); err != nil ||
						!bytes.Equal(projectDigest, projectReservation.RequestDigest) || projectState != "reserved" ||
						actorID != request.OwnerID || projectTaskID != request.TerminalDelivery.TaskID ||
						projectModelID != projectReservation.ModelID || rateProvider != projectReservation.Rate.Provider ||
						rateModel != projectReservation.Rate.Model || rateVersion != projectReservation.Rate.Version ||
						currency != projectReservation.Rate.Currency || inputRate != projectReservation.Rate.InputMicrosPerMillion ||
						outputRate != projectReservation.Rate.OutputMicrosPerMillion ||
						reservedInput != projectReservation.Usage.InputTokens || reservedOutput != projectReservation.Usage.OutputTokens ||
						reservedMicros != projectReservation.ReservedMicros {
						return domain.NewError(domain.CodeInvalidState, "project terminal delivery reservation is unavailable")
					}
				}
				return nil
			}
		}
		return domain.NewError(domain.CodeConflict, "model call was already dispatched; reconcile its result")
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("find model call: %w", err)
	}
	if !request.PersonalModel {
		var used int64
		var running int32
		var unknown bool
		err = tx.QueryRow(ctx, `SELECT COALESCE(SUM(CASE WHEN state='settled' THEN input_tokens+output_tokens WHEN state='rejected' THEN 0 ELSE reserved_tokens END),0),
			  count(*) FILTER (WHERE state IN ('prepared','dispatched')), COALESCE(bool_or(state='unknown'),false)
	  FROM model_call_ledger WHERE owner_id=$1 AND NOT personal_model`, request.OwnerID).Scan(&used, &running, &unknown)
		if err != nil {
			return fmt.Errorf("read model usage: %w", err)
		}
		if unknown {
			return domain.NewError(domain.CodeInvalidState, "model usage is unknown and requires reconciliation")
		}
		var claims int64
		if app.ModelCallSourceIsReserveLimited(request.Source) {
			claimTaskID := ""
			if request.Task != nil {
				claimTaskID = request.Task.TaskID
			}
			claims, err = modelBudgetCapacitySlotClaimsInTx(ctx, tx, request.OwnerID, claimTaskID, request.BudgetCallID)
			if err != nil {
				return err
			}
		}
		concurrencyLimit := app.EffectiveModelCallConcurrencyLimit(request.Source, maxConcurrent, request.InteractiveModelCallReserve)
		if int64(running)+claims >= int64(concurrencyLimit) {
			limited := domain.NewError(domain.CodeRateLimited, "model concurrency limit reached")
			limited.Details["reason"] = "model_concurrency_limit"
			limited.Details["stage"] = "reservation"
			return limited
		}
		if used > limit || request.ReservedTokens > limit-used {
			return domain.NewError(domain.CodeQuotaExceeded, "model token budget exceeded")
		}
	}
	budgetTaskID := ""
	if request.Task != nil {
		budgetTaskID = request.Task.TaskID
	} else if request.Review != nil {
		budgetTaskID = request.Review.Claim.TaskID
	} else if request.TerminalDelivery != nil {
		budgetTaskID = request.TerminalDelivery.TaskID
	}
	if budgetTaskID != "" {
		var taskUsed, taskLimit pgtype.Int8
		var contractVersion int16
		if err := tx.QueryRow(ctx, `SELECT t.usage_model_tokens,t.budget_model_tokens,COALESCE(scope.contract_version,0)::smallint
FROM tasks t LEFT JOIN task_budget_scopes scope ON scope.task_id=t.id AND scope.owner_id=t.owner_id WHERE t.id=$1`,
			budgetTaskID).Scan(&taskUsed, &taskLimit, &contractVersion); err != nil || !taskLimit.Valid || taskLimit.Int64 < 1 {
			return domain.NewError(domain.CodeInvalidState, "task model usage is unavailable")
		}
		if contractVersion == 1 {
			if !taskUsed.Valid {
				return domain.NewError(domain.CodeInvalidState, "task model usage is unknown and requires reconciliation")
			}
			var pending int64
			var unknown bool
			if err := tx.QueryRow(ctx, `SELECT COALESCE(SUM(reserved_tokens) FILTER (WHERE state IN ('prepared','dispatched')),0),
COALESCE(bool_or(state='unknown'),false) FROM model_call_ledger WHERE task_id=$1
AND source IN ('task','review','terminal_delivery')`, budgetTaskID).Scan(&pending, &unknown); err != nil {
				return fmt.Errorf("read Task work-chain model reservations: %w", err)
			}
			if unknown {
				return domain.NewError(domain.CodeInvalidState, "task model usage is unknown and requires reconciliation")
			}
			if taskUsed.Int64 > taskLimit.Int64 || pending > taskLimit.Int64-taskUsed.Int64 ||
				request.ReservedTokens > taskLimit.Int64-taskUsed.Int64-pending {
				budgetErr := domain.NewError(domain.CodeQuotaExceeded, "task model token allocation is exhausted")
				budgetErr.Details["reason"] = "task_model_budget_exhausted"
				budgetErr.Details["task_budget_tokens"] = taskLimit.Int64
				budgetErr.Details["task_usage_tokens"] = taskUsed.Int64
				budgetErr.Details["task_pending_reserved_tokens"] = pending
				budgetErr.Details["request_total_reserved_tokens"] = request.ReservedTokens
				return budgetErr
			}
		} else if request.Task != nil {
			if !taskUsed.Valid {
				return domain.NewError(domain.CodeInvalidState, "task model usage is unavailable")
			}
			var pending int64
			if err := tx.QueryRow(ctx, `SELECT COALESCE(SUM(reserved_tokens),0) FROM model_call_ledger WHERE task_id=$1 AND source='task' AND state IN ('prepared','dispatched')`, budgetTaskID).Scan(&pending); err != nil {
				return fmt.Errorf("read task model reservations: %w", err)
			}
			if taskUsed.Int64 > taskLimit.Int64 || pending > taskLimit.Int64-taskUsed.Int64 ||
				request.ReservedTokens > taskLimit.Int64-taskUsed.Int64-pending {
				budgetErr := domain.NewError(domain.CodeQuotaExceeded, "task model token budget exceeded")
				budgetErr.Details["reason"] = "task_model_budget_exhausted"
				budgetErr.Details["task_budget_tokens"] = taskLimit.Int64
				budgetErr.Details["task_usage_tokens"] = taskUsed.Int64
				budgetErr.Details["task_pending_reserved_tokens"] = pending
				budgetErr.Details["request_total_reserved_tokens"] = request.ReservedTokens
				return budgetErr
			}
		}
		if err := lockAndCheckTaskWorkItemModelBudgets(ctx, tx, request.OwnerID, budgetTaskID, request.ReservedTokens); err != nil {
			return err
		}
	}
	var taskID any
	if budgetTaskID != "" {
		taskID = budgetTaskID
	}
	if projectReservation != nil {
		if err := reserveProjectBudgetLedgerInTx(ctx, tx, *projectReservation); err != nil {
			return err
		}
	}
	var reviewTaskRevision, reviewResultSequence, reviewClaimGeneration any
	var reviewResultSHA256 any
	var terminalDeliveryID, terminalDeliveryClaimGeneration any
	if request.Review != nil {
		claim := request.Review.Claim
		reviewTaskRevision, reviewResultSequence, reviewResultSHA256, reviewClaimGeneration = claim.TaskRevision, claim.ResultEventSequence,
			claim.ResultSHA256, claim.ClaimGeneration
	}
	if request.TerminalDelivery != nil {
		terminalDeliveryID, terminalDeliveryClaimGeneration = request.TerminalDelivery.DeliveryID, request.TerminalDelivery.ClaimGeneration
	}
	if _, err := tx.Exec(ctx, `INSERT INTO model_call_ledger
		 (owner_id,source,call_id,request_digest,model_id,provider_model,task_id,reserved_tokens,state,created_at,personal_model,
		  review_task_revision,review_result_event_sequence,review_result_sha256,review_claim_generation,
		  terminal_delivery_id,terminal_delivery_claim_generation)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$16,clock_timestamp(),$9,$10,$11,$12,$13,$14,$15)`, request.OwnerID, string(request.Source), request.CallID,
		request.RequestDigest, request.ModelID, request.ProviderModel, taskID, request.ReservedTokens, request.PersonalModel,
		reviewTaskRevision, reviewResultSequence, reviewResultSHA256, reviewClaimGeneration,
		terminalDeliveryID, terminalDeliveryClaimGeneration, initialState); err != nil {
		return fmt.Errorf("reserve model call: %w", err)
	}
	if request.Source == app.ModelCallCompaction {
		if err := attachConversationSummaryModelCallInTx(ctx, tx, request); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) ModelTaskProjectID(ctx context.Context, fence app.ModelTaskFence) (string, error) {
	if !domain.ValidTaskID(fence.TaskID) || !domain.ValidUserID(fence.OwnerID) || !domain.ValidUserID(fence.InitiatorID) {
		return "", domain.NewError(domain.CodeUnauthenticated, "task model project scope is unavailable")
	}
	var projectID string
	if err := s.pool.QueryRow(ctx, `SELECT COALESCE(project_id,'') FROM tasks WHERE id=$1 AND owner_id=$2 AND initiator_id=$3`,
		fence.TaskID, fence.OwnerID, fence.InitiatorID).Scan(&projectID); err != nil {
		return "", domain.NewError(domain.CodeUnauthenticated, "task model project scope is unavailable")
	}
	if projectID != "" && !project.ValidID(projectID) {
		return "", domain.NewError(domain.CodeInternal, "task model project scope is invalid")
	}
	return projectID, nil
}

// ModelTaskProjectIDForReview resolves a review's project from its still-live,
// revision-bound Task claim rather than from caller-supplied scope.
func (s *Store) ModelTaskProjectIDForReview(ctx context.Context, fence app.TaskValidationReviewModelFence) (string, error) {
	if ctx == nil || !validTaskValidationReviewModelFence(fence) {
		return "", domain.NewError(domain.CodeUnauthenticated, "Task validation review project scope is unavailable")
	}
	var projectID string
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		var err error
		projectID, err = checkTaskValidationReviewModelFence(ctx, tx, fence)
		return err
	})
	if err != nil {
		return "", err
	}
	if projectID != "" && !project.ValidID(projectID) {
		return "", domain.NewError(domain.CodeInternal, "Task validation review project scope is invalid")
	}
	return projectID, nil
}

func validTaskValidationReviewModelFence(fence app.TaskValidationReviewModelFence) bool {
	return app.ValidTaskValidationReviewModelFence(fence) && !fence.Claim.LeaseExpiresAt.IsZero() &&
		fence.Claim.InitiatorID == fence.InitiatorID
}

func validReviewModelCallReservation(request app.ModelCallReservation) bool {
	if request.Source != app.ModelCallReview || request.Review == nil || request.Task != nil || request.Summary != nil ||
		!validTaskValidationReviewModelFence(*request.Review) || request.OwnerID != request.Review.InitiatorID {
		return false
	}
	expected, err := app.DSHTaskValidationReviewModelCallID(*request.Review)
	return err == nil && expected == request.CallID
}

func modelCallReviewAttributionMatches(taskID string, taskRevision, resultSequence int64, resultSHA256 string,
	claimGeneration int64, fence *app.TaskValidationReviewModelFence) bool {
	if fence == nil {
		return false
	}
	claim := fence.Claim
	return taskID == claim.TaskID && taskRevision == claim.TaskRevision && resultSequence == claim.ResultEventSequence &&
		resultSHA256 == fmt.Sprintf("%x", claim.ResultSHA256) && claimGeneration == claim.ClaimGeneration
}

// checkTaskValidationReviewModelFence locks the completed Task and review lease
// and verifies the exact revision-bound result claim before accounting a call.
func checkTaskValidationReviewModelFence(ctx context.Context, tx pgx.Tx, fence app.TaskValidationReviewModelFence) (string, error) {
	if ctx == nil || tx == nil || !validTaskValidationReviewModelFence(fence) {
		return "", domain.NewError(domain.CodeUnauthenticated, "Task validation review model fence is invalid")
	}
	claim := fence.Claim
	var taskOwnerID, initiatorID, conversationID, reviewOwnerID, projectID, taskStatus string
	var taskRevision, desiredRevision, reviewRevision, reviewSequence, reviewGeneration, eventRevision int64
	var taskHasResult bool
	var taskResultDigest, reviewDigest, eventDigest []byte
	var reviewState, leaseOwner, eventType string
	var leaseExpiresAt time.Time
	err := tx.QueryRow(ctx, `SELECT task.owner_id,task.initiator_id,task.conversation_id,COALESCE(task.project_id,''),task.status,
COALESCE(task.current_revision,-1),COALESCE(task.desired_revision,-1),task.result<>'',
sha256(convert_to(task.result,'UTF8')),review.owner_id,review.task_revision,review.result_event_sequence,review.result_sha256,
review.state,review.lease_owner,review.claim_generation,review.lease_expires_at,
event.event_type,event.task_revision,COALESCE(event.result_content_sha256,''::bytea)
FROM tasks task
JOIN task_validation_reviews review ON review.task_id=task.id AND review.task_revision=$3
JOIN task_events event ON event.task_id=task.id AND event.sequence=$4
	WHERE task.id=$1 AND review.state='processing' AND review.lease_owner=$5 AND review.claim_generation=$6
	AND review.owner_id=$2 AND review.result_event_sequence=$4 AND review.result_sha256=$7
	AND review.lease_expires_at=$8 AND review.lease_expires_at>clock_timestamp()
	FOR SHARE OF task,review`, claim.TaskID, claim.OwnerID, claim.TaskRevision, claim.ResultEventSequence,
		claim.LeaseOwner, claim.ClaimGeneration, claim.ResultSHA256, claim.LeaseExpiresAt).
		Scan(&taskOwnerID, &initiatorID, &conversationID, &projectID, &taskStatus, &taskRevision, &desiredRevision, &taskHasResult,
			&taskResultDigest, &reviewOwnerID, &reviewRevision, &reviewSequence, &reviewDigest, &reviewState, &leaseOwner,
			&reviewGeneration, &leaseExpiresAt, &eventType, &eventRevision, &eventDigest)
	if err != nil {
		return "", domain.NewError(domain.CodeConflict, "Task validation review model fence is no longer current")
	}
	if taskOwnerID != claim.OwnerID || reviewOwnerID != claim.OwnerID || initiatorID != fence.InitiatorID ||
		claim.InitiatorID != initiatorID || conversationID != claim.ConversationID || taskStatus != "completed" ||
		taskRevision != claim.TaskRevision || desiredRevision != claim.TaskRevision || !taskHasResult ||
		!bytes.Equal(taskResultDigest, claim.ResultSHA256) ||
		reviewRevision != claim.TaskRevision || reviewSequence != claim.ResultEventSequence || !bytes.Equal(reviewDigest, claim.ResultSHA256) ||
		reviewState != "processing" || leaseOwner != claim.LeaseOwner || reviewGeneration != claim.ClaimGeneration ||
		!leaseExpiresAt.Equal(claim.LeaseExpiresAt) || eventType != "task.result" || eventRevision != claim.TaskRevision ||
		!bytes.Equal(eventDigest, claim.ResultSHA256) {
		return "", domain.NewError(domain.CodeConflict, "Task validation review model fence is no longer current")
	}
	return projectID, nil
}

func projectTaskID(request app.ModelCallReservation) any {
	if request.Task == nil {
		if request.Review != nil {
			return request.Review.Claim.TaskID
		}
		if request.TerminalDelivery != nil {
			return request.TerminalDelivery.TaskID
		}
		return nil
	}
	return request.Task.TaskID
}

func (s *Store) BeginModelCallDispatch(ctx context.Context, request app.ModelCallReservation) error {
	_, err := s.beginModelCallDispatch(ctx, request, false)
	return err
}

func (s *Store) BeginModelCallDispatchWithTextStreaming(ctx context.Context, request app.ModelCallReservation) (bool, error) {
	if request.Source != app.ModelCallTask || request.Task == nil {
		return false, domain.InvalidArgument("model_call", "task streaming dispatch is invalid")
	}
	return s.beginModelCallDispatch(ctx, request, true)
}

func (s *Store) beginModelCallDispatch(ctx context.Context, request app.ModelCallReservation, requestStreaming bool) (bool, error) {
	if request.Source == app.ModelCallRoute || !domain.ValidUserID(request.OwnerID) || len(request.CallID) < 8 || len(request.CallID) > 128 ||
		(request.Source == app.ModelCallCompaction) != (request.Summary != nil) ||
		(request.Source == app.ModelCallReview) != (request.Review != nil) || request.Source == app.ModelCallReview && !validReviewModelCallReservation(request) ||
		(request.Source == app.ModelCallTerminalDelivery) != (request.TerminalDelivery != nil) ||
		request.Source == app.ModelCallTerminalDelivery && !validTaskTerminalDeliveryModelCallReservation(request) {
		return false, domain.InvalidArgument("model_call", "invalid model dispatch")
	}
	var streaming bool
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := lockModelLedgerOwner(ctx, tx, request.OwnerID); err != nil {
			return err
		}
		personal, err := modelCallIsPersonal(ctx, tx, request.OwnerID, request.Source, request.CallID)
		if err != nil {
			return err
		}
		if personal != request.PersonalModel {
			return domain.NewError(domain.CodeInvalidState, "model call attribution changed")
		}
		if !personal {
			if _, _, err := lockPlatformModelBudget(ctx, tx, request.OwnerID); err != nil {
				return err
			}
		}
		if err := lockTaskModelDispatchPrivacyInTx(ctx, tx, request); err != nil {
			return err
		}
		if err := checkModelCaller(ctx, tx, request, s.operationResultSealer.Load()); err != nil {
			return err
		}
		projectID := request.ProjectID
		switch request.Source {
		case app.ModelCallTask:
			if request.Task == nil {
				return domain.NewError(domain.CodeUnauthenticated, "task model project scope is unavailable")
			}
			if err := tx.QueryRow(ctx, `SELECT COALESCE(project_id,'') FROM tasks WHERE id=$1 AND owner_id=$2 AND initiator_id=$3`,
				request.Task.TaskID, request.Task.OwnerID, request.Task.InitiatorID).Scan(&projectID); err != nil || projectID != request.ProjectID {
				return domain.NewError(domain.CodeUnauthenticated, "task model project scope is unavailable")
			}
		case app.ModelCallReview:
			var err error
			projectID, err = checkTaskValidationReviewModelFence(ctx, tx, *request.Review)
			if err != nil || projectID != request.ProjectID {
				return domain.NewError(domain.CodeUnauthenticated, "Task validation review project scope is unavailable")
			}
		case app.ModelCallTerminalDelivery:
			var current bool
			var err error
			projectID, current, err = checkTaskTerminalDeliveryModelFenceInTx(ctx, tx, *request.TerminalDelivery)
			if err != nil || !current || projectID != request.ProjectID {
				return domain.NewError(domain.CodeUnauthenticated, "terminal delivery model project scope is unavailable")
			}
		}
		if projectID != "" {
			if _, _, err := lockProjectForActorInTx(ctx, tx, request.OwnerID, projectID, project.RoleMember, false); err != nil {
				return err
			}
			if !personal {
				var reserved bool
				if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM project_budget_ledger WHERE project_id=$1
AND source=$2 AND call_id=$3 AND actor_id=$4 AND task_id IS NOT DISTINCT FROM $5::text AND model_id=$6 AND status='reserved')`,
					projectID, string(request.Source), request.CallID, request.OwnerID, projectTaskID(request), request.ModelID).Scan(&reserved); err != nil || !reserved {
					return domain.NewError(domain.CodeInvalidState, "project model budget reservation is unavailable")
				}
			}
		}
		var state, modelID string
		var priorDigest []byte
		var storedTaskID string
		var reviewTaskRevision, reviewResultSequence, reviewClaimGeneration int64
		var reviewResultSHA256 string
		if err := tx.QueryRow(ctx, `SELECT state,model_id,request_digest,COALESCE(task_id,''),COALESCE(review_task_revision,-1),
COALESCE(review_result_event_sequence,-1),COALESCE(encode(review_result_sha256,'hex'),''),COALESCE(review_claim_generation,-1)
FROM model_call_ledger WHERE owner_id=$1 AND source=$2 AND call_id=$3 FOR UPDATE`,
			request.OwnerID, string(request.Source), request.CallID).Scan(&state, &modelID, &priorDigest, &storedTaskID,
			&reviewTaskRevision, &reviewResultSequence, &reviewResultSHA256, &reviewClaimGeneration); err != nil {
			return storeError("find model dispatch", "model call", err)
		}
		if request.BudgetPlanID != "" {
			if request.Source != app.ModelCallTask || state != "prepared" || modelID != request.ModelID || !bytes.Equal(priorDigest, request.RequestDigest) {
				return domain.NewError(domain.CodeInvalidState, "prepared model call is no longer awaiting dispatch")
			}
			if err := verifyTaskModelBudgetPreparationInTx(ctx, tx, request, map[string]bool{"prepared": true}, true); err != nil {
				return err
			}
		} else if state != "dispatched" || modelID != request.ModelID || !bytes.Equal(priorDigest, request.RequestDigest) {
			return domain.NewError(domain.CodeInvalidState, "model call is no longer awaiting dispatch")
		}
		if request.Source == app.ModelCallReview && !modelCallReviewAttributionMatches(storedTaskID, reviewTaskRevision,
			reviewResultSequence, reviewResultSHA256, reviewClaimGeneration, request.Review) {
			return domain.NewError(domain.CodeInvalidState, "Task validation review model call attribution changed")
		}
		if request.Source == app.ModelCallTerminalDelivery {
			if storedTaskID != request.TerminalDelivery.TaskID {
				return domain.NewError(domain.CodeInvalidState, "terminal delivery model call Task attribution changed")
			}
			if err := s.beginTerminalDeliveryModelDispatchInTx(ctx, tx, request); err != nil {
				return err
			}
		} else if request.BudgetPlanID != "" {
			result, err := tx.Exec(ctx, `UPDATE model_call_ledger SET state='dispatched',created_at=clock_timestamp()
WHERE owner_id=$1 AND source='task' AND call_id=$2 AND state='prepared'`, request.OwnerID, request.CallID)
			if err != nil || result.RowsAffected() != 1 {
				if err != nil {
					return fmt.Errorf("mark prepared model dispatch start: %w", err)
				}
				return domain.NewError(domain.CodeConflict, "prepared model call changed before dispatch")
			}
			result, err = tx.Exec(ctx, `UPDATE model_budget_preparations SET consumed_at=clock_timestamp()
WHERE owner_id=$1 AND source='task' AND call_id=$2 AND plan_id=$3 AND budget_call_id=$4 AND consumed_at IS NULL`,
				request.OwnerID, request.CallID, request.BudgetPlanID, request.BudgetCallID)
			if err != nil || result.RowsAffected() != 1 {
				if err != nil {
					return fmt.Errorf("consume prepared model budget plan: %w", err)
				}
				return domain.NewError(domain.CodeConflict, "prepared model budget plan changed before dispatch")
			}
		} else if _, err := tx.Exec(ctx, `UPDATE model_call_ledger SET created_at=clock_timestamp()
WHERE owner_id=$1 AND source=$2 AND call_id=$3 AND state='dispatched'`, request.OwnerID, string(request.Source), request.CallID); err != nil {
			return fmt.Errorf("mark model dispatch start: %w", err)
		}
		if requestStreaming {
			err := tx.QueryRow(ctx, `SELECT state='verified' FROM model_text_streaming_capabilities
WHERE model_id=$1 AND connection_version=$2 FOR SHARE`, request.ModelID, request.ConnectionVersion).Scan(&streaming)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("check task streaming dispatch proof: %w", err)
			}
			if streaming {
				fence := request.Task
				var taskRevision int64
				if err := tx.QueryRow(ctx, `SELECT current_revision FROM tasks WHERE id=$1 AND owner_id=$2`, fence.TaskID, fence.OwnerID).Scan(&taskRevision); err != nil {
					return fmt.Errorf("read task streaming dispatch revision: %w", err)
				}
				root := fence.AgentRootSessionID
				if root == "" {
					root = fence.AgentSessionID
				}
				if _, err := tx.Exec(ctx, `INSERT INTO model_text_streaming_dispatches
(owner_id,source,call_id,task_id,task_owner_id,initiator_id,task_revision,model_id,connection_version,agent_instance_id,agent_generation,
 agent_session_id,agent_root_session_id,lease_owner,lease_version,authorization_version,through_sequence,engine_version,profile_version)
VALUES ($1,'task',$2,$3,$4,$1,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17)`, request.OwnerID, request.CallID,
					fence.TaskID, fence.OwnerID, taskRevision, request.ModelID, request.ConnectionVersion, fence.AgentInstanceID, fence.AgentGeneration,
					fence.AgentSessionID, root, fence.LeaseOwner, fence.LeaseVersion, fence.AuthorizationVersion, fence.ThroughSequence,
					fence.EngineVersion, fence.ProfileVersion); err != nil {
					return fmt.Errorf("record task streaming dispatch proof: %w", err)
				}
			}
		}
		return nil
	})
	return streaming, err
}

// shortcut: the existing ledger has no distinct pre-dispatch state; call only
// when the gateway can prove no provider request was sent.
func (s *Store) AbandonModelCallReservation(ctx context.Context, request app.ModelCallReservation) error {
	adaptiveBudget := request.BudgetPlanID != "" || request.BudgetCallID != "" || request.BudgetRequestDigest != ""
	if !domain.ValidUserID(request.OwnerID) || !domain.ValidModelConnectionID(request.ModelID) ||
		len(request.RequestDigest) != 32 || request.ReservedTokens <= 0 || len(request.CallID) < 8 || len(request.CallID) > 128 ||
		(request.ProjectID != "" && !project.ValidID(request.ProjectID)) ||
		(request.Source != app.ModelCallClient && request.Source != app.ModelCallChat && request.Source != app.ModelCallTask &&
			request.Source != app.ModelCallProbe && request.Source != app.ModelCallCompaction && request.Source != app.ModelCallReview &&
			request.Source != app.ModelCallTerminalDelivery) ||
		(request.Source == app.ModelCallTask) != (request.Task != nil) ||
		(request.Source == app.ModelCallCompaction) != (request.Summary != nil) ||
		(request.Source == app.ModelCallReview) != (request.Review != nil) || request.Source == app.ModelCallReview && !validReviewModelCallReservation(request) ||
		(request.Source == app.ModelCallTerminalDelivery) != (request.TerminalDelivery != nil) ||
		request.Source == app.ModelCallTerminalDelivery && !validTaskTerminalDeliveryModelCallReservation(request) ||
		(request.Task != nil && request.Task.InitiatorID != request.OwnerID) ||
		(request.ProjectID != "" && request.Source == app.ModelCallProbe) {
		return domain.InvalidArgument("model_call", "invalid model reservation release")
	}
	if adaptiveBudget && (request.Source != app.ModelCallTask || request.BudgetPlanID == "" || request.BudgetCallID == "" ||
		!app.ValidModelBudgetRequestDigest(request.BudgetRequestDigest)) {
		return domain.InvalidArgument("model_call", "invalid adaptive model reservation release")
	}
	return s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := lockModelLedgerOwner(ctx, tx, request.OwnerID); err != nil {
			return err
		}
		personal, err := modelCallIsPersonal(ctx, tx, request.OwnerID, request.Source, request.CallID)
		if err != nil {
			return err
		}
		if personal != request.PersonalModel {
			return domain.NewError(domain.CodeInvalidState, "model call attribution changed")
		}
		if !personal {
			if _, _, err := lockPlatformModelBudget(ctx, tx, request.OwnerID); err != nil {
				return err
			}
		}
		if adaptiveBudget {
			if err := verifyTaskModelBudgetPreparationInTx(ctx, tx, request, map[string]bool{"prepared": true, "dispatched": true}, false); err != nil {
				return err
			}
		}
		if request.Source == app.ModelCallTerminalDelivery {
			if _, current, err := checkTaskTerminalDeliveryModelFenceInTx(ctx, tx, *request.TerminalDelivery); err != nil {
				return err
			} else if !current {
				return domain.NewError(domain.CodeConflict, "terminal delivery model claim is no longer current")
			}
		}
		expectedTaskID := ""
		if request.Task != nil {
			expectedTaskID = request.Task.TaskID
		} else if request.Review != nil {
			expectedTaskID = request.Review.Claim.TaskID
		} else if request.TerminalDelivery != nil {
			expectedTaskID = request.TerminalDelivery.TaskID
		}
		if request.ProjectID != "" && !personal {
			if err := lockProjectByIDInTx(ctx, tx, request.ProjectID); err != nil {
				return err
			}
			var state, actorID, modelID, providerModel, taskID string
			var reservedInput, reservedOutput int64
			err := tx.QueryRow(ctx, `SELECT status,actor_id,model_id,rate_model,COALESCE(task_id,''),reserved_input_tokens,reserved_output_tokens
FROM project_budget_ledger WHERE project_id=$1 AND source=$2 AND call_id=$3 FOR UPDATE`,
				request.ProjectID, string(request.Source), request.CallID).
				Scan(&state, &actorID, &modelID, &providerModel, &taskID, &reservedInput, &reservedOutput)
			if err != nil {
				return storeError("find project model reservation release", "project model call", err)
			}
			if state != "reserved" || actorID != request.OwnerID || modelID != request.ModelID || providerModel != request.ProviderModel || taskID != expectedTaskID ||
				reservedInput > math.MaxInt64-reservedOutput || reservedInput+reservedOutput != request.ReservedTokens {
				return domain.NewError(domain.CodeConflict, "project model reservation is no longer undispatched")
			}
		}
		var state, modelID, providerModel, taskID string
		var priorDigest []byte
		var reservedTokens int64
		var reviewTaskRevision, reviewResultSequence, reviewClaimGeneration int64
		var reviewResultSHA256 string
		var terminalDeliveryID, terminalDeliveryClaimGeneration *int64
		var terminalDeliveryDispatchStarted bool
		if err := tx.QueryRow(ctx, `SELECT state,model_id,provider_model,request_digest,COALESCE(task_id,''),reserved_tokens,
COALESCE(review_task_revision,-1),COALESCE(review_result_event_sequence,-1),COALESCE(encode(review_result_sha256,'hex'),''),
COALESCE(review_claim_generation,-1),terminal_delivery_id,terminal_delivery_claim_generation,terminal_delivery_dispatch_started FROM model_call_ledger
WHERE owner_id=$1 AND source=$2 AND call_id=$3 FOR UPDATE`, request.OwnerID, string(request.Source), request.CallID).
			Scan(&state, &modelID, &providerModel, &priorDigest, &taskID, &reservedTokens, &reviewTaskRevision,
				&reviewResultSequence, &reviewResultSHA256, &reviewClaimGeneration,
				&terminalDeliveryID, &terminalDeliveryClaimGeneration, &terminalDeliveryDispatchStarted); err != nil {
			return storeError("find model reservation release", "model call", err)
		}
		stateAllowed := state == "dispatched" || adaptiveBudget && state == "prepared"
		if !stateAllowed || modelID != request.ModelID || providerModel != request.ProviderModel ||
			taskID != expectedTaskID || reservedTokens != request.ReservedTokens || !bytes.Equal(priorDigest, request.RequestDigest) {
			return domain.NewError(domain.CodeConflict, "model reservation is no longer undispatched")
		}
		if request.Source == app.ModelCallReview && !modelCallReviewAttributionMatches(taskID, reviewTaskRevision,
			reviewResultSequence, reviewResultSHA256, reviewClaimGeneration, request.Review) {
			return domain.NewError(domain.CodeConflict, "Task validation review reservation attribution changed")
		}
		if request.Source == app.ModelCallTerminalDelivery && (terminalDeliveryID == nil || terminalDeliveryClaimGeneration == nil ||
			*terminalDeliveryID != request.TerminalDelivery.DeliveryID || taskID != expectedTaskID || terminalDeliveryDispatchStarted) {
			return domain.NewError(domain.CodeConflict, "terminal delivery model reservation may already have been dispatched")
		}
		if adaptiveBudget {
			result, err := tx.Exec(ctx, `DELETE FROM model_budget_preparations
WHERE owner_id=$1 AND source='task' AND call_id=$2 AND plan_id=$3 AND budget_call_id=$4`,
				request.OwnerID, request.CallID, request.BudgetPlanID, request.BudgetCallID)
			if err != nil {
				return fmt.Errorf("delete undispatched model budget plan: %w", err)
			}
			if result.RowsAffected() != 1 {
				return domain.NewError(domain.CodeConflict, "model budget plan changed before release")
			}
		}
		if request.ProjectID != "" && !personal {
			result, err := tx.Exec(ctx, `DELETE FROM project_budget_ledger WHERE project_id=$1 AND source=$2 AND call_id=$3 AND status='reserved'`,
				request.ProjectID, string(request.Source), request.CallID)
			if err != nil {
				return fmt.Errorf("release project model budget reservation: %w", err)
			}
			if result.RowsAffected() != 1 {
				return domain.NewError(domain.CodeConflict, "project model reservation changed before release")
			}
		} else {
			var projectHold bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM project_budget_ledger WHERE actor_id=$1 AND source=$2 AND call_id=$3)`,
				request.OwnerID, string(request.Source), request.CallID).Scan(&projectHold); err != nil {
				return fmt.Errorf("check project model reservation before release: %w", err)
			}
			if projectHold {
				return domain.NewError(domain.CodeConflict, "project model reservation identity is unavailable")
			}
		}
		deleteState := `state='dispatched'`
		if adaptiveBudget {
			deleteState = `state IN ('prepared','dispatched')`
		}
		result, err := tx.Exec(ctx, `DELETE FROM model_call_ledger WHERE owner_id=$1 AND source=$2 AND call_id=$3
AND `+deleteState+` AND model_id=$4 AND request_digest=$5`, request.OwnerID, string(request.Source), request.CallID,
			request.ModelID, request.RequestDigest)
		if err != nil {
			return fmt.Errorf("release model token reservation: %w", err)
		}
		if result.RowsAffected() != 1 {
			return domain.NewError(domain.CodeConflict, "model reservation changed before release")
		}
		return nil
	})
}

// ValidateTaskModelDelivery rechecks the same Task/Agent/model authorization
// after provider usage has settled and before any response reaches DSH.
func (s *Store) ValidateTaskModelDelivery(ctx context.Context, request app.ModelCallReservation) error {
	if ctx == nil || request.Source != app.ModelCallTask || request.Task == nil || request.OwnerID != request.Task.InitiatorID {
		return domain.InvalidArgument("model_call", "task model delivery identity is invalid")
	}
	return s.WithTx(ctx, func(tx pgx.Tx) error {
		return checkModelCaller(ctx, tx, request, s.operationResultSealer.Load())
	})
}

// Recovery reads no new user data. It only keeps a previously dispatched
// provider response open while the same authorized model connection exists.
func (s *Store) ValidateTaskModelRecoveryConfiguration(ctx context.Context, request app.ModelCallReservation) error {
	if ctx == nil || request.Source != app.ModelCallTask || request.Task == nil || request.OwnerID != request.Task.InitiatorID {
		return domain.InvalidArgument("model_call", "task model recovery identity is invalid")
	}
	return s.WithTx(ctx, func(tx pgx.Tx) error {
		var allowed, personal bool
		err := tx.QueryRow(ctx, `SELECT checked_at IS NOT NULL AND capability_text AND (NOT $4 OR capability_tools)
 AND (NOT $5 OR capability_vision) AND (owner_id IS NULL OR owner_id=$2) AND model_name=$3 AND updated_at=$6,
 owner_id IS NOT NULL FROM model_connections WHERE id=$1 FOR SHARE`, request.ModelID, request.OwnerID, request.ProviderModel,
			request.NeedsTools, request.NeedsVision, request.ConnectionVersion).Scan(&allowed, &personal)
		if err != nil || !allowed || personal != request.PersonalModel {
			return domain.NewError(domain.CodeNotFound, "task model recovery configuration is unavailable")
		}
		return nil
	})
}

func checkModelCaller(ctx context.Context, tx pgx.Tx, request app.ModelCallReservation, sealers ...*app.Sealer) error {
	return checkModelCallerWithScheduledRecovery(ctx, tx, request, false, sealers...)
}

// A budget hold may be prepared for a scheduled recovery. Actual dispatch
// must still consume the specific attempt and pass the stricter caller check.
func checkModelCallerWithScheduledRecovery(ctx context.Context, tx pgx.Tx, request app.ModelCallReservation, allowScheduledRecovery bool, sealers ...*app.Sealer) error {
	var status, role string
	userLock := " FOR SHARE"
	if request.Source == app.ModelCallTask && request.Task != nil {
		permit, err := projectWorkspaceModelPermit(ctx, *request.Task)
		if err != nil {
			return err
		}
		if permit != nil && request.OwnerID == permit.actorID {
			// The active outer Workspace transaction already holds this user.
			userLock = ""
		}
	}
	if err := tx.QueryRow(ctx, `SELECT status,role FROM users WHERE id=$1`+userLock, request.OwnerID).Scan(&status, &role); err != nil || status != "approved" {
		return domain.NewError(domain.CodeUnauthenticated, "model caller is unavailable")
	}
	switch request.Source {
	case app.ModelCallClient, app.ModelCallChat, app.ModelCallProbe:
		if request.Task != nil || request.Principal.UserID != request.OwnerID ||
			(request.Principal.Kind != identity.KindSession && request.Principal.Kind != identity.KindClient) {
			return domain.NewError(domain.CodeUnauthenticated, "model caller is unavailable")
		}
		if request.Principal.ClientInstallationID != "" {
			if err := checkModelInstallation(ctx, tx, request.Principal.ClientInstallationID, request.OwnerID); err != nil {
				return err
			}
		} else if request.Principal.Kind == identity.KindClient {
			return domain.NewError(domain.CodeUnauthenticated, "model caller installation is unavailable")
		}
		var active bool
		err := tx.QueryRow(ctx, `SELECT revoked_at IS NULL AND expires_at>clock_timestamp() AND kind=$3 AND COALESCE(client_installation_id,'')=$4
 FROM tokens WHERE id=$1 AND owner_id=$2 FOR SHARE`, request.Principal.TokenID, request.OwnerID, string(request.Principal.Kind), request.Principal.ClientInstallationID).Scan(&active)
		if err != nil || !active {
			return domain.NewError(domain.CodeUnauthenticated, "model caller credential is unavailable")
		}
	case app.ModelCallTask:
		if request.Task == nil || request.Task.InitiatorID != request.OwnerID {
			return domain.NewError(domain.CodeUnauthenticated, "task model authorization is unavailable")
		}
		if err := checkTaskModelFence(ctx, tx, *request.Task, request.ModelID, allowScheduledRecovery); err != nil {
			return err
		}
	case app.ModelCallRoute:
		if request.Task != nil || request.Route == nil || request.Route.Claim.Message.ActorID != request.OwnerID {
			return domain.NewError(domain.CodeUnauthenticated, "route model authorization is unavailable")
		}
		var sealer *app.Sealer
		if len(sealers) > 0 {
			sealer = sealers[0]
		}
		if err := checkConversationRouteModelFence(ctx, tx, *request.Route, request.ModelID, sealer); err != nil {
			return err
		}
	case app.ModelCallCompaction:
		if err := checkConversationSummaryModelFence(ctx, tx, request); err != nil {
			return err
		}
	case app.ModelCallReview:
		if request.Task != nil || request.Summary != nil || !validReviewModelCallReservation(request) ||
			request.OwnerID != request.Review.InitiatorID {
			return domain.NewError(domain.CodeUnauthenticated, "Task validation review model authorization is unavailable")
		}
		projectID, err := checkTaskValidationReviewModelFence(ctx, tx, *request.Review)
		if err != nil {
			return err
		}
		if projectID != request.ProjectID {
			return domain.NewError(domain.CodeUnauthenticated, "Task validation review project scope is unavailable")
		}
	case app.ModelCallTerminalDelivery:
		if !validTaskTerminalDeliveryModelCallReservation(request) || request.OwnerID != request.TerminalDelivery.InitiatorID ||
			request.TerminalDelivery.ModelCallID != request.CallID {
			return domain.NewError(domain.CodeUnauthenticated, "terminal delivery model authorization is unavailable")
		}
		projectID, current, err := checkTaskTerminalDeliveryModelFenceInTx(ctx, tx, *request.TerminalDelivery)
		if err != nil {
			return err
		}
		if !current || projectID != request.ProjectID {
			return domain.NewError(domain.CodeUnauthenticated, "terminal delivery model project scope is unavailable")
		}
	default:
		return domain.InvalidArgument("model_call", "invalid model call source")
	}
	var modelAllowed, personal bool
	probe := request.Source == app.ModelCallProbe
	admin := request.Principal.Kind == identity.KindSession && request.Principal.ClientInstallationID == "" &&
		request.Principal.Role.IsAdmin() && identity.Role(role).IsAdmin()
	err := tx.QueryRow(ctx, `SELECT (CASE WHEN $7 THEN (owner_id=$2 OR (owner_id IS NULL AND $8))
 ELSE checked_at IS NOT NULL AND capability_text AND (NOT $4 OR capability_tools) AND (NOT $5 OR capability_vision)
   AND (owner_id IS NULL OR owner_id=$2) END) AND model_name=$3 AND updated_at=$6, owner_id IS NOT NULL
 FROM model_connections WHERE id=$1 FOR SHARE`, request.ModelID, request.OwnerID, request.ProviderModel,
		request.NeedsTools, request.NeedsVision, request.ConnectionVersion, probe, admin).Scan(&modelAllowed, &personal)
	if err != nil || !modelAllowed || personal != request.PersonalModel {
		return domain.NewError(domain.CodeNotFound, "model connection not found")
	}
	return nil
}

func checkModelInstallation(ctx context.Context, tx pgx.Tx, id, ownerID string) error {
	var active bool
	err := tx.QueryRow(ctx, `SELECT revoked_at IS NULL AND expires_at>clock_timestamp() FROM client_installations
 WHERE id=$1 AND owner_id=$2 FOR SHARE`, id, ownerID).Scan(&active)
	if err != nil || !active {
		return domain.NewError(domain.CodeUnauthenticated, "model caller installation is unavailable")
	}
	return nil
}

func projectWorkspaceModelPermit(ctx context.Context, fence app.ModelTaskFence) (*workspaceMutationPermit, error) {
	permit := projectWorkspaceTaskPermit(ctx, fence.TaskID, fence.InitiatorID)
	if permit == nil {
		return nil, nil
	}
	rootSessionID := fence.AgentRootSessionID
	if rootSessionID == "" {
		rootSessionID = fence.AgentSessionID
	}
	if permit.taskOwnerID != fence.OwnerID || permit.leaseOwner != fence.LeaseOwner || permit.leaseVersion != fence.LeaseVersion ||
		permit.agentID != fence.AgentInstanceID || permit.agentGeneration != fence.AgentGeneration ||
		permit.agentSessionID != rootSessionID || permit.authorization.Version != fence.AuthorizationVersion {
		return nil, domain.NewError(domain.CodeUnauthenticated, "task Workspace authorization changed")
	}
	return permit, nil
}

func checkTaskModelFence(ctx context.Context, tx pgx.Tx, fence app.ModelTaskFence, modelID string, allowScheduledRecovery bool) error {
	rootSessionID := fence.AgentRootSessionID
	if rootSessionID == "" {
		rootSessionID = fence.AgentSessionID
	}
	projectID, err := lockTaskInitiatorInTx(ctx, tx, fence.TaskID, fence.OwnerID, fence.InitiatorID)
	if err != nil {
		return err
	}
	// Keep project membership and the selected Workspace resource/grant locked
	// before the Task row; revocation follows the same resource-first order.
	workspaceFence, err := lockProjectTaskWorkspaceFence(ctx, tx, fence.TaskID, false)
	if err != nil {
		if domain.CodeOf(err) == domain.CodeNotFound || domain.CodeOf(err) == domain.CodeForbidden ||
			domain.CodeOf(err) == domain.CodeUnauthenticated || domain.CodeOf(err) == domain.CodeConflict {
			return domain.NewError(domain.CodeUnauthenticated, "task Workspace authorization is unavailable")
		}
		return err
	}
	if workspaceFence.projectID != projectID || workspaceFence.actorID != fence.InitiatorID {
		return domain.NewError(domain.CodeUnauthenticated, "task Workspace authorization is unavailable")
	}
	hostTarget, err := lockTaskModelHostTarget(ctx, tx, fence, workspaceFence)
	if err != nil {
		return domain.NewError(domain.CodeUnauthenticated, "task Host authorization is unavailable")
	}
	gate, err := requireOwnerExecutionEnabled(ctx, tx, fence.InitiatorID, nil)
	if err != nil {
		return domain.NewError(domain.CodeUnauthenticated, "task execution authorization is unavailable")
	}
	var status, location, leaseOwner, agentID, sessionID, engineVersion, profileVersion, taskModel, authKind, tokenID, installationID string
	var authScopes []string
	var leaseVersion, generation, authVersion, through, executionEpoch, currentRevision, desiredRevision int64
	var leaseValid, authValid bool
	var checkpointDigest []byte
	var hostID, workspaceID *string
	var taskInitiatorID, taskProjectID string
	err = tx.QueryRow(ctx, `SELECT initiator_id,COALESCE(project_id,''),status,execution_location,lease_owner,lease_version,
 agent_instance_id,agent_generation,agent_session_id,agent_engine_version,agent_profile_version,auth_version,
 checkpoint_through_seq,checkpoint_digest,model_id,
 auth_kind,auth_token_id,auth_scopes,COALESCE(auth_client_installation_id,''),execution_epoch,host_id,workspace_id,current_revision,desired_revision
	FROM tasks WHERE id=$1 AND owner_id=$2 FOR UPDATE`, fence.TaskID, fence.OwnerID).Scan(
		&taskInitiatorID, &taskProjectID, &status, &location, &leaseOwner, &leaseVersion,
		&agentID, &generation, &sessionID, &engineVersion, &profileVersion, &authVersion, &through, &checkpointDigest, &taskModel,
		&authKind, &tokenID, &authScopes, &installationID, &executionEpoch, &hostID, &workspaceID, &currentRevision, &desiredRevision)
	if err != nil {
		return domain.NewError(domain.CodeUnauthenticated, "task model execution fence is unavailable")
	}
	if projectID != "" {
		if err := verifyProjectTaskWorkspaceFence(ctx, tx, fence.TaskID, workspaceFence); err != nil {
			return err
		}
	}
	if err := tx.QueryRow(ctx, `SELECT COALESCE(lease_expires_at>clock_timestamp(),false),
COALESCE(auth_kind='schedule_task' OR auth_expires_at>clock_timestamp(),false)
 FROM tasks WHERE id=$1`, fence.TaskID).Scan(&leaseValid, &authValid); err != nil {
		return fmt.Errorf("check task model execution expiry: %w", err)
	}
	if taskInitiatorID != fence.InitiatorID || taskProjectID != projectID ||
		status != "running" || location != "server" || !leaseValid || !authValid || currentRevision != desiredRevision ||
		leaseOwner != fence.LeaseOwner || leaseVersion != fence.LeaseVersion || agentID != fence.AgentInstanceID ||
		generation != fence.AgentGeneration || sessionID != rootSessionID || authVersion != fence.AuthorizationVersion ||
		engineVersion != fence.EngineVersion || profileVersion != fence.ProfileVersion ||
		taskModel != modelID || len(checkpointDigest) != 32 || gate.epoch != executionEpoch {
		return domain.NewError(domain.CodeUnauthenticated, "task model execution fence is unavailable")
	}
	if err := lockActiveAgentLease(ctx, tx, app.AgentInstanceFence{
		TaskID: fence.TaskID, OwnerID: fence.OwnerID, InitiatorID: fence.InitiatorID, AgentInstanceID: fence.AgentInstanceID,
		AgentGeneration: fence.AgentGeneration, AgentSessionID: rootSessionID,
		LeaseOwner: fence.LeaseOwner, LeaseVersion: fence.LeaseVersion,
		AuthorizationVersion: fence.AuthorizationVersion, EngineVersion: fence.EngineVersion,
		ProfileVersion: fence.ProfileVersion,
	}); err != nil {
		return err
	}
	var parentSessionID, stepID string
	var sessionThrough int64
	var sessionDigest []byte
	if err := tx.QueryRow(ctx, `SELECT COALESCE(parent_session_id,''),COALESCE(step_id,''),checkpoint_through_seq,checkpoint_digest
FROM task_agent_sessions WHERE task_id=$1 AND owner_id=$2 AND session_id=$3 FOR UPDATE`,
		fence.TaskID, fence.OwnerID, fence.AgentSessionID).Scan(&parentSessionID, &stepID, &sessionThrough, &sessionDigest); errors.Is(err, pgx.ErrNoRows) {
		return domain.NewError(domain.CodeUnauthenticated, "task model Agent Session is unavailable")
	} else if err != nil {
		return fmt.Errorf("lock task model Agent Session: %w", err)
	}
	recoveryCall := fence.RecoveryCallID != "" && fence.RecoveryDSHCallID != ""
	rootCheckpointAdvanced := false
	checkpointThrough := fence.ThroughSequence
	if fence.AgentSessionID == rootSessionID {
		if parentSessionID != "" || stepID != "" || sessionThrough != through || !bytes.Equal(sessionDigest, checkpointDigest) {
			return domain.NewError(domain.CodeInvalidState, "task model root checkpoint is not committed")
		}
		if !recoveryCall && sessionThrough != fence.ThroughSequence {
			if sessionThrough > fence.ThroughSequence {
				rootCheckpointAdvanced = true
				checkpointThrough = sessionThrough
			} else {
				return domain.NewError(domain.CodeInvalidState, "task model root checkpoint is not committed")
			}
		}
		if recoveryCall && sessionThrough < fence.ThroughSequence {
			return domain.NewError(domain.CodeInvalidState, "task model root checkpoint is not committed")
		}
	} else {
		underRoot, err := agentSessionDescendsFrom(ctx, tx, fence.TaskID, fence.OwnerID, fence.AgentSessionID, rootSessionID)
		if err != nil {
			return fmt.Errorf("verify task model Agent Session ancestry: %w", err)
		}
		if parentSessionID == "" || stepID == "" || !underRoot {
			return domain.NewError(domain.CodeUnauthenticated, "task model Agent Session is outside the active tree")
		}
		var stepStatus string
		if err := tx.QueryRow(ctx, `SELECT status FROM task_steps WHERE task_id=$1 AND id=$2 FOR UPDATE`, fence.TaskID, stepID).Scan(&stepStatus); err != nil {
			return fmt.Errorf("lock task model child Agent TaskStep: %w", err)
		}
		if stepStatus != "running" {
			return domain.NewError(domain.CodeUnauthenticated, "task model child Agent Session is not running")
		}
	}
	if (!recoveryCall && sessionThrough != fence.ThroughSequence && !rootCheckpointAdvanced) ||
		(recoveryCall && sessionThrough < fence.ThroughSequence) || len(sessionDigest) != 32 {
		return domain.NewError(domain.CodeInvalidState, "task model Agent Session checkpoint head is not committed")
	}
	var checkpoint bool
	if recoveryCall {
		err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM task_model_recovery_schedules recovery
JOIN task_agent_checkpoints c ON c.task_id=recovery.task_id AND c.owner_id=recovery.owner_id
JOIN task_agent_instances i ON i.task_id=c.task_id AND i.owner_id=c.owner_id
 AND i.agent_generation=c.agent_generation AND i.agent_instance_id=c.agent_instance_id
 AND i.agent_session_id=c.agent_root_session_id AND i.engine_version=c.engine_version
 AND i.profile_version=c.profile_version AND i.auth_version=c.auth_version AND i.lease_version=c.lease_version
WHERE recovery.task_id=$1 AND recovery.owner_id=$2 AND recovery.recovery_call_id=$10
 AND recovery.recovery_dsh_call_id=$11 AND (recovery.state='attempting' OR ($12 AND recovery.state='scheduled'))
 AND (recovery.not_before IS NULL OR recovery.not_before <= clock_timestamp())
 AND c.agent_session_id=$3 AND c.agent_root_session_id=$4
 AND c.through_seq=$5 AND c.digest=recovery.checkpoint_digest
 AND octet_length($6::bytea)=32
 AND c.auth_version=$7 AND c.engine_version=$8 AND c.profile_version=$9
 AND c.agent_generation<=recovery.agent_generation AND c.lease_version<=recovery.failed_lease_version
 AND i.state='stopped' AND ((i.stop_receipt IS NOT NULL AND i.stop_receipt_digest=sha256(i.stop_receipt))
   OR (i.guardian_stop_attestation IS NOT NULL AND i.guardian_stop_attestation_digest=sha256(i.guardian_stop_attestation))))`,
			fence.TaskID, fence.OwnerID, fence.AgentSessionID, rootSessionID, fence.ThroughSequence, sessionDigest,
			fence.AuthorizationVersion, fence.EngineVersion, fence.ProfileVersion,
			fence.RecoveryCallID, fence.RecoveryDSHCallID, allowScheduledRecovery).Scan(&checkpoint)
	} else {
		err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM task_agent_checkpoints c
JOIN task_agent_instances i ON i.task_id=c.task_id AND i.owner_id=c.owner_id
 AND i.agent_generation=c.agent_generation AND i.agent_instance_id=c.agent_instance_id
 AND i.agent_session_id=c.agent_root_session_id AND i.engine_version=c.engine_version
 AND i.profile_version=c.profile_version AND i.auth_version=c.auth_version AND i.lease_version=c.lease_version
WHERE c.task_id=$1 AND c.owner_id=$2 AND c.agent_session_id=$3 AND c.agent_root_session_id=$4
 AND c.through_seq=$5 AND c.digest=$6 AND c.auth_version=$7 AND c.engine_version=$8 AND c.profile_version=$9
 AND ((c.agent_generation=$10 AND i.state='active') OR (c.agent_generation<$10 AND i.state='stopped')))`,
			fence.TaskID, fence.OwnerID, fence.AgentSessionID, rootSessionID, checkpointThrough, sessionDigest,
			fence.AuthorizationVersion, fence.EngineVersion, fence.ProfileVersion, fence.AgentGeneration).Scan(&checkpoint)
	}
	if err != nil {
		return fmt.Errorf("verify task model checkpoint: %w", err)
	}
	if !checkpoint {
		return domain.NewError(domain.CodeInvalidState, "task checkpoint is not committed")
	}
	// Resource ownership and revocation are checked before installation credentials.
	currentHostID := ""
	if hostID != nil {
		currentHostID = *hostID
	}
	if err := verifyTaskModelHostAuthorization(ctx, tx, fence, hostTarget, currentHostID); err != nil {
		return err
	}
	if workspaceID != nil {
		workspaceOwner := fence.InitiatorID
		if projectID != "" {
			workspaceOwner = workspaceFence.workspaceOwnerID
		}
		var allowed bool
		err := tx.QueryRow(ctx, `SELECT owner_id=$2 AND state='ready' AND deleted_at IS NULL
		FROM workspaces WHERE id=$1 FOR SHARE`, *workspaceID, workspaceOwner).Scan(&allowed)
		if err != nil || !allowed {
			return domain.NewError(domain.CodeUnauthenticated, "task Workspace authorization is unavailable")
		}
	}
	finishFenceAuthorization := func(err error) error {
		if err != nil {
			return err
		}
		if !rootCheckpointAdvanced {
			return nil
		}
		checkpointErr := domain.NewError(domain.CodeInvalidState, "task model root checkpoint is not committed")
		checkpointErr.Details["reason"] = "task_checkpoint_advanced"
		return checkpointErr
	}
	permit, err := projectWorkspaceModelPermit(ctx, fence)
	if err != nil {
		return err
	}
	if permit != nil {
		// The outer Workspace operation already holds these credential rows.
		// Confirm the exact Task and authorization before reusing its locks;
		// locking them again can deadlock behind a queued revocation.
		current, err := sqlcgen.New(tx).GetTask(ctx, sqlcgen.GetTaskParams{ID: fence.TaskID, OwnerID: fence.OwnerID})
		if err != nil || !projectWorkspaceAuthorizationPermit(ctx, current) {
			return domain.NewError(domain.CodeUnauthenticated, "task Workspace authorization changed")
		}
		return finishFenceAuthorization(checkAgentCheckpointAuthorization(ctx, tx, fence.InitiatorID, fence.TaskID, authKind, tokenID, authScopes, installationID))
	}
	switch authKind {
	case string(identity.KindScheduleTask):
		if !scheduleTaskScopeStringsValid(authScopes) || !schedule.ValidRunID(tokenID) || installationID != "" || hostID == nil {
			return domain.NewError(domain.CodeUnauthenticated, "scheduled Task authorization is unavailable")
		}
		var linked bool
		err := tx.QueryRow(ctx, `SELECT EXISTS (
  SELECT 1 FROM schedule_runs r JOIN schedules s ON s.id=r.schedule_id AND s.owner_id=r.owner_id
  WHERE r.id=$1 AND r.owner_id=$2 AND r.task_id=$3 AND s.host_id=$4
)`, tokenID, fence.InitiatorID, fence.TaskID, *hostID).Scan(&linked)
		if err != nil || !linked {
			return domain.NewError(domain.CodeUnauthenticated, "scheduled Task authorization is unavailable")
		}
		return finishFenceAuthorization(nil)
	case string(identity.KindClient):
		if !domain.ValidClientInstallationID(installationID) {
			return domain.NewError(domain.CodeUnauthenticated, "task installation is unavailable")
		}
		return finishFenceAuthorization(checkModelInstallation(ctx, tx, installationID, fence.InitiatorID))
	case string(identity.KindSession), string(identity.KindAPIKey):
		if !domain.ValidTokenID(tokenID) {
			return domain.NewError(domain.CodeUnauthenticated, "task credential is unavailable")
		}
		var active bool
		query := `SELECT revoked_at IS NULL AND kind=$3 FROM tokens WHERE id=$1 AND owner_id=$2 FOR SHARE`
		if authKind == string(identity.KindAPIKey) {
			query = `SELECT revoked_at IS NULL AND expires_at>clock_timestamp() AND kind=$3 FROM tokens WHERE id=$1 AND owner_id=$2 FOR SHARE`
		}
		if err := tx.QueryRow(ctx, query, tokenID, fence.InitiatorID, authKind).Scan(&active); err != nil || !active {
			return domain.NewError(domain.CodeUnauthenticated, "task credential is unavailable")
		}
		if installationID != "" {
			return finishFenceAuthorization(checkModelInstallation(ctx, tx, installationID, fence.InitiatorID))
		}
		return finishFenceAuthorization(nil)
	default:
		return domain.NewError(domain.CodeUnauthenticated, "task authorization is unavailable")
	}
}

// Lock the known Host identity rather than re-reading the Task after locking
// its gates; a concurrent bind is rejected when the Task row is rechecked.
func lockTaskModelHostTarget(ctx context.Context, tx pgx.Tx, fence app.ModelTaskFence,
	workspaceFence projectTaskWorkspaceFence) (agentHostTarget, error) {
	target := agentHostTarget{TaskHostID: workspaceFence.hostID, TaskActorID: workspaceFence.actorID}
	var ownerID string
	if target.TaskHostID != "" {
		if err := tx.QueryRow(ctx, `SELECT owner_id FROM hosts WHERE id=$1`, target.TaskHostID).Scan(&ownerID); err != nil {
			return agentHostTarget{}, domain.NewError(domain.CodeUnauthenticated, "task Host authorization is unavailable")
		}
	}
	if workspaceFence.projectID != "" && workspaceFence.workspaceID != "" {
		if target.TaskHostID != "" && ownerID != workspaceFence.workspaceOwnerID {
			return agentHostTarget{}, domain.NewError(domain.CodeUnauthenticated, "task Host authorization is unavailable")
		}
	} else if err := lockTaskHostOwnerGates(ctx, tx, fence.InitiatorID, ownerID); err != nil {
		return agentHostTarget{}, err
	}
	target, err := lockAgentHostTargetIdentity(ctx, tx, fence.TaskID, fence.OwnerID, target.TaskHostID, target.TaskActorID)
	if err != nil || target.OwnerID != ownerID {
		return agentHostTarget{}, domain.NewError(domain.CodeUnauthenticated, "task Host authorization is unavailable")
	}
	return target, nil
}

// Revocation locks the Host owner's execution gate before the Host row.
func lockTaskHostOwnerGates(ctx context.Context, tx pgx.Tx, actorID, hostOwnerID string) error {
	first, second := actorID, hostOwnerID
	if second != "" && second < first {
		first, second = second, first
	}
	lock := func(ownerID string) error {
		permit, _ := ctx.Value(workspaceMutationPermitKey{}).(*workspaceMutationPermit)
		if permit != nil && permit.active.Load() && (ownerID == permit.actorID || ownerID == permit.workspaceOwnerID) {
			// The outer Workspace operation holds this gate until its nested
			// transaction returns. Do not wait behind a queued revocation.
			return nil
		}
		_, err := lockOwnerExecutionControl(ctx, tx, ownerID, false)
		return err
	}
	if err := lock(first); err != nil {
		return err
	}
	if second != "" && second != first {
		if err := lock(second); err != nil {
			return err
		}
	}
	return nil
}

// Host availability is a tool concern. Model access to an already-bound shared
// Host only requires the same independently authorized member grant captured
// by the Agent; stopped runtimes and control transitions do not block text.
func verifyTaskModelHostAuthorization(ctx context.Context, tx pgx.Tx, fence app.ModelTaskFence,
	target agentHostTarget, hostID string) error {
	unavailable := func() error {
		return domain.NewError(domain.CodeUnauthenticated, "task Host authorization is unavailable")
	}
	if target.TaskHostID != hostID || target.TaskActorID != fence.InitiatorID {
		return unavailable()
	}
	if hostID == "" {
		return nil
	}
	if target.OwnerID == "" || target.Deleted || target.State == "deleting" || target.State == "deleted" {
		return unavailable()
	}
	if target.OwnerID == fence.InitiatorID {
		return nil
	}
	allowed, err := hasControlPermission(ctx, tx, hostID, target.OwnerID, fence.InitiatorID, string(host.PermissionDesktopControl))
	if err != nil {
		return fmt.Errorf("verify task model Host grant: %w", err)
	}
	if !allowed || !target.HasActiveGrant || target.GrantVersion == "" || target.GrantCreatedAt.IsZero() {
		return unavailable()
	}
	fingerprint := fingerprintHostMemberGrant(target.GrantCreatedAt, target.GrantVersion, target.GrantPermissions)
	var matches bool
	err = tx.QueryRow(ctx, `SELECT COALESCE(host_id,'')=$4 AND COALESCE(host_owner_id,'')=$5
 AND COALESCE(host_actor_id,'')=$6 AND COALESCE(host_permission,'')=$7 AND COALESCE(host_authorization_kind,'')='member'
 AND COALESCE(host_grant_fingerprint,'')=$8 FROM task_agent_instances
WHERE task_id=$1 AND owner_id=$2 AND agent_generation=$3 AND agent_instance_id=$9 FOR SHARE`,
		fence.TaskID, fence.OwnerID, fence.AgentGeneration, hostID, target.OwnerID, fence.InitiatorID,
		string(host.PermissionDesktopControl), fingerprint, fence.AgentInstanceID).Scan(&matches)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && !matches {
		return unavailable()
	}
	if err != nil {
		return fmt.Errorf("verify task model Agent Host grant: %w", err)
	}
	return nil
}

func (s *Store) SettleModelCall(ctx context.Context, settlement app.ModelCallSettlement) error {
	taskCall := settlement.TaskCall
	taskCallValid := taskCall != nil && taskCall.Source == app.ModelCallTask && taskCall.Task != nil &&
		taskCall.OwnerID == settlement.OwnerID && taskCall.CallID == settlement.CallID && len(taskCall.RequestDigest) == 32
	reviewCall := settlement.ReviewCall
	reviewCallValid := reviewCall != nil && validReviewModelCallReservation(*reviewCall) && reviewCall.OwnerID == settlement.OwnerID &&
		reviewCall.CallID == settlement.CallID && len(reviewCall.RequestDigest) == 32
	terminalDeliveryCall := settlement.TerminalDeliveryCall
	terminalDeliveryCallValid := validTerminalDeliverySettlementCall(terminalDeliveryCall, settlement.OwnerID, settlement.CallID)
	if settlement.Source == app.ModelCallRoute || !domain.ValidUserID(settlement.OwnerID) || settlement.CallID == "" ||
		(settlement.Source == app.ModelCallCompaction) != (settlement.Summary != nil) ||
		(settlement.Source == app.ModelCallReview && !settlement.Unknown && !settlement.ResponseInvalid && settlement.ReviewCall == nil) ||
		(settlement.Source == app.ModelCallTerminalDelivery && !settlement.Unknown && !settlement.ResponseInvalid && settlement.TerminalDeliveryCall == nil) ||
		settlement.ReviewCall != nil && !reviewCallValid ||
		settlement.TerminalDeliveryCall != nil && !terminalDeliveryCallValid ||
		settlement.Source != app.ModelCallCompaction && settlement.Source != app.ModelCallTask && settlement.Source != app.ModelCallReview &&
			settlement.Source != app.ModelCallTerminalDelivery &&
			(len(settlement.ResponseCiphertext) != 0 || len(settlement.ResponseDigest) != 0 || len(settlement.ResponseTextDigest) != 0 || settlement.ResponseInvalid) ||
		settlement.Source == app.ModelCallReview && ((len(settlement.ResponseCiphertext) != 0) != (len(settlement.ResponseDigest) != 0) ||
			len(settlement.ResponseCiphertext) > app.MaxTaskValidationReviewModelResponseCiphertext ||
			len(settlement.ResponseDigest) != 0 && len(settlement.ResponseDigest) != 32 ||
			len(settlement.ResponseTextDigest) != 0 && len(settlement.ResponseTextDigest) != 32 ||
			settlement.Unknown && len(settlement.ResponseCiphertext) != 0 || settlement.ResponseInvalid && len(settlement.ResponseCiphertext) != 0 ||
			(settlement.Unknown || settlement.ResponseInvalid) && len(settlement.ResponseTextDigest) != 0 ||
			!settlement.Unknown && !settlement.ResponseInvalid && (len(settlement.ResponseCiphertext) == 0 || len(settlement.ResponseTextDigest) != 32)) ||
		settlement.Source == app.ModelCallTerminalDelivery && ((len(settlement.ResponseCiphertext) != 0) != (len(settlement.ResponseDigest) != 0) ||
			len(settlement.ResponseCiphertext) > app.MaxTaskTerminalDeliveryModelResponseCiphertext ||
			len(settlement.ResponseDigest) != 0 && len(settlement.ResponseDigest) != 32 ||
			len(settlement.ResponseTextDigest) != 0 && len(settlement.ResponseTextDigest) != 32 ||
			(settlement.Unknown || settlement.ResponseInvalid) && (len(settlement.ResponseCiphertext) != 0 || len(settlement.ResponseTextDigest) != 0) ||
			!settlement.Unknown && !settlement.ResponseInvalid && (len(settlement.ResponseCiphertext) == 0 || len(settlement.ResponseTextDigest) != 32)) ||
		settlement.TaskCall != nil && !taskCallValid ||
		settlement.TaskCall != nil && settlement.ReviewCall != nil || settlement.TaskCall != nil && settlement.TerminalDeliveryCall != nil ||
		settlement.ReviewCall != nil && settlement.TerminalDeliveryCall != nil ||
		settlement.Source == app.ModelCallTask && (len(settlement.ResponseTextDigest) != 0 ||
			((len(settlement.ResponseCiphertext) != 0) != (len(settlement.ResponseDigest) != 0) ||
				len(settlement.ResponseDigest) != 0 && len(settlement.ResponseDigest) != 32 ||
				len(settlement.ResponseCiphertext) != 0 && (!taskCallValid || len(settlement.ResponseCiphertext) > app.MaxTaskModelResponseCiphertext) ||
				settlement.TaskCall != nil && len(settlement.ResponseCiphertext) == 0)) ||
		settlement.Unknown && (len(settlement.ResponseCiphertext) != 0 || len(settlement.ResponseDigest) != 0 || len(settlement.ResponseTextDigest) != 0 || settlement.TaskCall != nil) ||
		settlement.ResponseInvalid && (len(settlement.ResponseCiphertext) != 0 || len(settlement.ResponseDigest) != 0 || len(settlement.ResponseTextDigest) != 0 || settlement.TaskCall != nil) ||
		!settlement.Unknown && !settlement.ResponseInvalid && settlement.Source == app.ModelCallCompaction &&
			(len(settlement.ResponseCiphertext) == 0 || len(settlement.ResponseCiphertext) > app.MaxConversationSummaryCiphertext || len(settlement.ResponseDigest) != 32 || len(settlement.ResponseTextDigest) != 0) ||
		(!settlement.Unknown && (!settlement.Usage.Known || settlement.Usage.InputTokens < 0 || settlement.Usage.OutputTokens < 0 ||
			settlement.Usage.InputTokens > math.MaxInt64-settlement.Usage.OutputTokens)) {
		return domain.InvalidArgument("model_call", "invalid model settlement")
	}
	var responseRejected error
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := lockModelLedgerOwner(ctx, tx, settlement.OwnerID); err != nil {
			return err
		}
		personal, err := modelCallIsPersonal(ctx, tx, settlement.OwnerID, settlement.Source, settlement.CallID)
		if err != nil {
			return err
		}
		if !personal {
			if _, _, err := lockPlatformModelBudget(ctx, tx, settlement.OwnerID); err != nil {
				return err
			}
		}
		var state string
		var taskID *string
		var input, output *int64
		var accountRequestDigest []byte
		var reviewTaskRevision, reviewResultSequence, reviewClaimGeneration *int64
		var reviewResultSHA256 []byte
		var terminalDeliveryID, terminalDeliveryClaimGeneration *int64
		var terminalDeliveryDispatchStarted bool
		err = tx.QueryRow(ctx, `SELECT state,task_id,input_tokens,output_tokens,request_digest,review_task_revision,
review_result_event_sequence,review_result_sha256,review_claim_generation,terminal_delivery_id,
terminal_delivery_claim_generation,terminal_delivery_dispatch_started FROM model_call_ledger
 WHERE owner_id=$1 AND source=$2 AND call_id=$3 FOR UPDATE`, settlement.OwnerID, string(settlement.Source), settlement.CallID).
			Scan(&state, &taskID, &input, &output, &accountRequestDigest, &reviewTaskRevision, &reviewResultSequence, &reviewResultSHA256,
				&reviewClaimGeneration, &terminalDeliveryID, &terminalDeliveryClaimGeneration, &terminalDeliveryDispatchStarted)
		if err != nil {
			return storeError("find model settlement", "model call", err)
		}
		if settlement.Source == app.ModelCallReview {
			if taskID == nil || reviewTaskRevision == nil || reviewResultSequence == nil || reviewClaimGeneration == nil {
				return domain.NewError(domain.CodeInvalidState, "Task validation review model call attribution changed")
			}
			if reviewCall != nil && (*taskID != reviewCall.Review.Claim.TaskID ||
				!bytes.Equal(accountRequestDigest, reviewCall.RequestDigest) ||
				*reviewTaskRevision != reviewCall.Review.Claim.TaskRevision || *reviewResultSequence != reviewCall.Review.Claim.ResultEventSequence ||
				!bytes.Equal(reviewResultSHA256, reviewCall.Review.Claim.ResultSHA256) || *reviewClaimGeneration != reviewCall.Review.Claim.ClaimGeneration) {
				return domain.NewError(domain.CodeInvalidState, "Task validation review model call attribution changed")
			}
		}
		if settlement.Source == app.ModelCallTerminalDelivery {
			storedTaskID := ""
			if taskID != nil {
				storedTaskID = *taskID
			}
			if err := verifyTerminalDeliveryLedgerAttribution(ctx, tx, settlement.OwnerID, settlement.CallID, storedTaskID,
				accountRequestDigest, terminalDeliveryID, terminalDeliveryClaimGeneration, terminalDeliveryDispatchStarted, terminalDeliveryCall); err != nil {
				return err
			}
		}
		if state != "dispatched" {
			if state == "unknown" && !settlement.Unknown {
				if settlement.TaskCall != nil || settlement.ReviewCall != nil {
					return domain.NewError(domain.CodeInvalidState, "unknown Task model calls cannot deliver a saved response")
				}
				if settlement.Source == app.ModelCallCompaction {
					return domain.NewError(domain.CodeInvalidState, "unknown conversation summary model usage requires reconciliation")
				}
				_, err = tx.Exec(ctx, `UPDATE model_call_ledger SET state='settled',input_tokens=$4,output_tokens=$5,settled_at=clock_timestamp()
 WHERE owner_id=$1 AND source=$2 AND call_id=$3 AND state='unknown'`, settlement.OwnerID, string(settlement.Source), settlement.CallID,
					settlement.Usage.InputTokens, settlement.Usage.OutputTokens)
				if err != nil {
					return fmt.Errorf("settle late model usage: %w", err)
				}
				if settlement.Source == app.ModelCallTerminalDelivery && !settlement.ResponseInvalid {
					stored, err := storeTaskTerminalDeliveryModelResponseInTx(ctx, tx, terminalDeliveryCall,
						settlement.ResponseCiphertext, settlement.ResponseDigest)
					if err != nil {
						return err
					}
					if !stored {
						responseRejected = domain.NewError(domain.CodeConflict, "terminal delivery model response source is no longer current")
					}
				}
				if taskID != nil && isTaskAttributedModelCallSource(settlement.Source) {
					if err := refreshTaskModelUsageForCallInTx(ctx, tx, *taskID, settlement.OwnerID, settlement.Source); err != nil {
						return fmt.Errorf("rebuild late task model usage: %w", err)
					}
				}
				return nil
			}
			if (state == "unknown" && settlement.Unknown) || (state == "settled" && !settlement.Unknown &&
				input != nil && output != nil && *input == settlement.Usage.InputTokens && *output == settlement.Usage.OutputTokens) {
				if state == "settled" && settlement.Source == app.ModelCallTask {
					return verifySettledTaskModelResponseInTx(ctx, tx, settlement)
				}
				if state == "settled" && settlement.Source == app.ModelCallReview && settlement.ReviewCall != nil && !settlement.ResponseInvalid {
					return verifySettledTaskValidationReviewModelResponseInTx(ctx, tx, settlement)
				}
				if state == "settled" && settlement.Source == app.ModelCallTerminalDelivery && terminalDeliveryCall != nil && !settlement.ResponseInvalid {
					return verifySettledTerminalDeliveryModelResponseInTx(ctx, tx, terminalDeliveryCall,
						settlement.ResponseCiphertext, settlement.ResponseDigest, false)
				}
				return nil
			}
			return domain.NewError(domain.CodeIdempotencyConflict, "model settlement was already recorded differently")
		}
		if settlement.Unknown {
			_, err = tx.Exec(ctx, `UPDATE model_call_ledger SET state='unknown',settled_at=clock_timestamp()
 WHERE owner_id=$1 AND source=$2 AND call_id=$3`, settlement.OwnerID, string(settlement.Source), settlement.CallID)
		} else {
			_, err = tx.Exec(ctx, `UPDATE model_call_ledger SET state='settled',input_tokens=$4,output_tokens=$5,settled_at=clock_timestamp()
 WHERE owner_id=$1 AND source=$2 AND call_id=$3`, settlement.OwnerID, string(settlement.Source), settlement.CallID,
				settlement.Usage.InputTokens, settlement.Usage.OutputTokens)
		}
		if err != nil {
			return fmt.Errorf("settle model usage: %w", err)
		}
		if settlement.Source == app.ModelCallCompaction {
			if err := recordConversationSummaryModelResultInTx(ctx, tx, settlement); err != nil {
				return err
			}
		}
		if settlement.Source == app.ModelCallTask {
			if _, err := recordTaskModelResponseInTx(ctx, tx, settlement); err != nil {
				if !taskModelResponseFenceRejected(err) {
					return err
				}
				responseRejected = err
			}
		}
		if settlement.Source == app.ModelCallReview && !settlement.Unknown && !settlement.ResponseInvalid {
			if _, err := recordTaskValidationReviewModelResponseInTx(ctx, tx, settlement); err != nil {
				return err
			}
		}
		if settlement.Source == app.ModelCallTerminalDelivery && !settlement.Unknown && !settlement.ResponseInvalid {
			stored, err := storeTaskTerminalDeliveryModelResponseInTx(ctx, tx, terminalDeliveryCall,
				settlement.ResponseCiphertext, settlement.ResponseDigest)
			if err != nil {
				return err
			}
			if !stored {
				responseRejected = domain.NewError(domain.CodeConflict, "terminal delivery model response source is no longer current")
			}
		}
		if taskID != nil && isTaskAttributedModelCallSource(settlement.Source) {
			if err := refreshTaskModelUsageForCallInTx(ctx, tx, *taskID, settlement.OwnerID, settlement.Source); err != nil {
				return fmt.Errorf("settle task model usage: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	return responseRejected
}

var _ app.ModelCallStore = (*Store)(nil)
