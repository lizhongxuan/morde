package postgres

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
	"morde/server/internal/store/postgres/sqlcgen"
)

func (s *Store) ConfirmTaskRequirementRebaseDisposition(ctx context.Context,
	command app.TaskRequirementRebaseConfirmationCommand) (app.TaskRequirementRebaseConfirmation, error) {
	if ctx == nil || !domain.ValidTaskID(command.TaskID) || !domain.ValidUserID(command.ActorUserID) ||
		!validTaskRequirementConfirmationPrincipalKind(command.ActorPrincipalKind) || command.TaskRevision < 0 ||
		command.PlanRevision < 1 || command.PlanEventSequence < 1 || !validTaskRequirementRebaseRequirementID(command.PriorRequirementID) ||
		!validTaskRequirementConfirmationDigest(command.DispositionDigest) || !validProjectIdempotencyKey(command.IdempotencyKey) {
		return app.TaskRequirementRebaseConfirmation{}, domain.InvalidArgument("task_requirement_rebase_confirmation", "confirmation identity is invalid")
	}
	var result app.TaskRequirementRebaseConfirmation
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		// Match Task progress lock order: Workspace/membership fence, then Task.
		workspaceFence, err := lockProjectTaskWorkspaceFence(ctx, tx, command.TaskID, false)
		if err != nil {
			return err
		}
		ownerID, err := taskOwnerIDForActor(ctx, tx, command.TaskID, command.ActorUserID, true, true)
		if err != nil {
			return err
		}
		if err := verifyProjectTaskWorkspaceFence(ctx, tx, command.TaskID, workspaceFence); err != nil {
			return err
		}
		row, err := sqlcgen.New(tx).GetTask(ctx, sqlcgen.GetTaskParams{ID: command.TaskID, OwnerID: ownerID})
		if errors.Is(err, pgx.ErrNoRows) {
			return missingTaskError()
		}
		if err != nil {
			return fmt.Errorf("read Task for requirement rebase confirmation: %w", err)
		}
		if row.CurrentRevision != row.DesiredRevision || row.CurrentRevision != command.TaskRevision || row.OwnerID != ownerID {
			return domain.NewError(domain.CodeConflict, "task requirement rebase confirmation revision is stale")
		}
		if row.Status == "cancelling" || row.Status == "cancelled" {
			return domain.NewError(domain.CodeConflict, "cancelled Task cannot confirm a requirement rebase")
		}
		authorized, err := requireCurrentTaskAuthorization(ctx, tx, row)
		if err != nil {
			return err
		}
		if !authorized {
			return domain.NewError(domain.CodeUnauthenticated, "current Task authorization is unavailable")
		}

		current, eventSequence, err := latestTaskPlanWithSequence(ctx, tx, command.TaskID, command.TaskRevision)
		if err != nil {
			return err
		}
		if current == nil || eventSequence != command.PlanEventSequence || current.Revision != command.PlanRevision ||
			current.TaskRevision != command.TaskRevision {
			return domain.NewError(domain.CodeConflict, "current Task plan changed before requirement rebase confirmation")
		}
		var payload []byte
		if err := tx.QueryRow(ctx, `SELECT payload FROM task_events WHERE task_id=$1 AND sequence=$2 AND event_type='task.plan'`,
			command.TaskID, eventSequence).Scan(&payload); err != nil {
			return fmt.Errorf("read current task plan event for rebase confirmation: %w", err)
		}
		var planEvent appTaskPlanEvent
		if len(payload) < 2 || len(payload) > 64<<10 || json.Unmarshal(payload, &planEvent) != nil ||
			planEvent.TaskRevision != command.TaskRevision ||
			planEvent.PlanRevision != command.PlanRevision || planEvent.Detail.AuthorizationVersion != row.AuthVersion ||
			planEvent.Detail.CallID == "" || planEvent.Detail.AgentSessionID == "" || len(planEvent.Detail.FingerprintSHA256) != 64 {
			return domain.NewError(domain.CodeInvalidState, "stored task plan rebase confirmation event is invalid")
		}
		commit := app.CloudDSHTaskPlanCommit{TaskID: command.TaskID, OwnerID: ownerID,
			AgentSessionID: planEvent.Detail.AgentSessionID, AuthorizationVersion: planEvent.Detail.AuthorizationVersion,
			CallID: planEvent.Detail.CallID, Plan: planEvent.Plan, FingerprintSHA256: planEvent.Detail.FingerprintSHA256}
		if app.ValidateCloudDSHTaskPlanEvent(payload, commit) != nil {
			return domain.NewError(domain.CodeInvalidState, "stored task plan rebase confirmation fingerprint is invalid")
		}
		previous, _, err := latestTaskPlanBeforeRevision(ctx, tx, command.TaskID, command.TaskRevision)
		if err != nil {
			return err
		}
		if previous == nil || previous.RequirementManifest == nil || current.RequirementRebase == nil {
			return domain.NewError(domain.CodeConflict, "current Task has no confirmable requirement rebase")
		}
		if err := validateCloudDSHTaskPlanRebaseAgainstPrevious(*current, previous); err != nil {
			return domain.NewError(domain.CodeInvalidState, "stored task requirement rebase is invalid")
		}
		priorDigest, err := previous.RequirementManifestDigest()
		if err != nil || priorDigest != previous.RequirementManifest.Digest ||
			current.RequirementRebase.PriorTaskRevision != previous.TaskRevision || current.RequirementRebase.PriorPlanRevision != previous.Revision {
			return domain.NewError(domain.CodeInvalidState, "stored prior Task requirement manifest changed")
		}
		currentDigest, err := current.RequirementManifestDigest()
		if err != nil || currentDigest != current.RequirementManifest.Digest {
			return domain.NewError(domain.CodeInvalidState, "stored current Task requirement manifest changed")
		}
		review, err := app.BuildTaskRequirementRebaseReview(command.TaskID, command.ActorUserID, row.AuthVersion,
			current, previous, eventSequence, nil)
		if err != nil {
			return err
		}
		var selected *app.TaskRequirementRebaseDispositionReview
		for i := range review.Dispositions {
			if review.Dispositions[i].PriorRequirementID == command.PriorRequirementID {
				selected = &review.Dispositions[i]
				break
			}
		}
		if selected == nil || !selected.RequiresConfirmation || selected.DispositionDigest != command.DispositionDigest {
			return domain.NewError(domain.CodeConflict, "task requirement rebase disposition digest is stale")
		}

		replay, found, err := readTaskRequirementRebaseConfirmationByIdempotency(ctx, tx, ownerID, command.TaskID, command.IdempotencyKey)
		if err != nil {
			return err
		}
		if found {
			if !sameTaskRequirementRebaseConfirmation(replay, command, ownerID, row.AuthVersion,
				current, previous, eventSequence, selected) {
				return domain.NewError(domain.CodeIdempotencyConflict, "task requirement rebase confirmation idempotency key was reused")
			}
			result = replay
			return nil
		}
		var itemExists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM task_requirement_rebase_confirmations
WHERE task_id=$1 AND plan_event_sequence=$2 AND prior_requirement_id=$3)`, command.TaskID,
			command.PlanEventSequence, string(command.PriorRequirementID)).Scan(&itemExists); err != nil {
			return fmt.Errorf("check existing per-item task requirement rebase confirmation: %w", err)
		}
		if itemExists {
			return domain.NewError(domain.CodeConflict, "task requirement rebase item was already confirmed")
		}

		targetIDs := append([]task.PlanVerificationRequirementID{}, selectedTargetIDs(*current, command.PriorRequirementID)...)
		sort.Slice(targetIDs, func(i, j int) bool { return targetIDs[i] < targetIDs[j] })
		targetBytes, err := json.Marshal(targetIDs)
		if err != nil {
			return fmt.Errorf("encode task requirement rebase confirmation targets: %w", err)
		}
		priorDigestBytes, _ := hex.DecodeString(priorDigest)
		currentDigestBytes, _ := hex.DecodeString(currentDigest)
		dispositionDigestBytes, _ := hex.DecodeString(selected.DispositionDigest)
		var confirmedAt time.Time
		err = tx.QueryRow(ctx, `INSERT INTO task_requirement_rebase_confirmations
  (task_id,owner_id,task_revision,plan_revision,plan_event_sequence,prior_task_revision,prior_plan_revision,
   prior_manifest_digest,current_manifest_digest,prior_requirement_id,action,current_requirement_ids,
   disposition_digest,confirmed_by_user_id,confirmed_by_principal_kind,task_authorization_version,idempotency_key)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17)
RETURNING confirmed_at`, command.TaskID, ownerID, command.TaskRevision, command.PlanRevision, eventSequence,
			previous.TaskRevision, previous.Revision, priorDigestBytes, currentDigestBytes, string(command.PriorRequirementID),
			string(selected.Action), targetBytes, dispositionDigestBytes, command.ActorUserID, command.ActorPrincipalKind,
			row.AuthVersion, command.IdempotencyKey).Scan(&confirmedAt)
		if err != nil {
			return fmt.Errorf("persist task requirement rebase item confirmation: %w", err)
		}
		result = app.TaskRequirementRebaseConfirmation{TaskID: command.TaskID, OwnerID: ownerID,
			TaskRevision: command.TaskRevision, PlanRevision: command.PlanRevision, PlanEventSequence: eventSequence,
			PriorTaskRevision: previous.TaskRevision, PriorPlanRevision: previous.Revision,
			PriorManifestDigest: priorDigest, CurrentManifestDigest: currentDigest,
			PriorRequirementID: command.PriorRequirementID, Action: selected.Action,
			CurrentRequirementIDs: targetIDs, DispositionDigest: selected.DispositionDigest,
			ConfirmedByUserID: command.ActorUserID, ConfirmedByPrincipalKind: command.ActorPrincipalKind,
			TaskAuthorizationVersion: row.AuthVersion, IdempotencyKey: command.IdempotencyKey, ConfirmedAt: confirmedAt}
		return nil
	})
	if err != nil {
		return app.TaskRequirementRebaseConfirmation{}, err
	}
	return result, nil
}

func selectedTargetIDs(current task.Plan, priorID task.PlanVerificationRequirementID) []task.PlanVerificationRequirementID {
	for _, disposition := range current.RequirementRebase.Dispositions {
		if disposition.PriorRequirementID == priorID {
			return disposition.CurrentRequirementIDs
		}
	}
	return nil
}

func readTaskRequirementRebaseConfirmationByIdempotency(ctx context.Context, tx pgx.Tx, ownerID, taskID, key string) (
	app.TaskRequirementRebaseConfirmation, bool, error) {
	var result app.TaskRequirementRebaseConfirmation
	var priorDigest, currentDigest, dispositionDigest, targetBytes []byte
	err := tx.QueryRow(ctx, `SELECT task_id,owner_id,task_revision,plan_revision,plan_event_sequence,prior_task_revision,prior_plan_revision,
prior_manifest_digest,current_manifest_digest,prior_requirement_id,action,current_requirement_ids,disposition_digest,
confirmed_by_user_id,confirmed_by_principal_kind,task_authorization_version,idempotency_key,confirmed_at
FROM task_requirement_rebase_confirmations WHERE owner_id=$1 AND task_id=$2 AND idempotency_key=$3`, ownerID, taskID, key).
		Scan(&result.TaskID, &result.OwnerID, &result.TaskRevision, &result.PlanRevision, &result.PlanEventSequence,
			&result.PriorTaskRevision, &result.PriorPlanRevision, &priorDigest, &currentDigest,
			&result.PriorRequirementID, &result.Action, &targetBytes, &dispositionDigest,
			&result.ConfirmedByUserID, &result.ConfirmedByPrincipalKind, &result.TaskAuthorizationVersion,
			&result.IdempotencyKey, &result.ConfirmedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return app.TaskRequirementRebaseConfirmation{}, false, nil
	}
	if err != nil {
		return app.TaskRequirementRebaseConfirmation{}, false, fmt.Errorf("read task requirement rebase confirmation idempotency record: %w", err)
	}
	if err := decodeTaskRequirementRebaseConfirmation(&result, priorDigest, currentDigest, targetBytes, dispositionDigest); err != nil {
		return app.TaskRequirementRebaseConfirmation{}, false, err
	}
	return result, true, nil
}

func sameTaskRequirementRebaseConfirmation(prior app.TaskRequirementRebaseConfirmation,
	command app.TaskRequirementRebaseConfirmationCommand, ownerID string, authorizationVersion int64,
	current, previous *task.Plan, eventSequence int64, disposition *app.TaskRequirementRebaseDispositionReview) bool {
	if current == nil || previous == nil || disposition == nil || current.RequirementRebase == nil {
		return false
	}
	targetIDs := selectedTargetIDs(*current, command.PriorRequirementID)
	return prior.TaskID == command.TaskID && prior.OwnerID == ownerID && prior.TaskRevision == command.TaskRevision &&
		prior.PlanRevision == command.PlanRevision && prior.PlanEventSequence == eventSequence &&
		prior.PriorTaskRevision == previous.TaskRevision && prior.PriorPlanRevision == previous.Revision &&
		prior.PriorManifestDigest == previous.RequirementManifest.Digest &&
		prior.CurrentManifestDigest == current.RequirementManifest.Digest &&
		prior.PriorRequirementID == command.PriorRequirementID && prior.Action == disposition.Action &&
		sameTaskRequirementRebaseTargetIDs(prior.CurrentRequirementIDs, targetIDs) &&
		prior.DispositionDigest == command.DispositionDigest && prior.ConfirmedByUserID == command.ActorUserID &&
		prior.ConfirmedByPrincipalKind == command.ActorPrincipalKind && prior.TaskAuthorizationVersion == authorizationVersion &&
		prior.IdempotencyKey == command.IdempotencyKey && !prior.ConfirmedAt.IsZero()
}

func sameTaskRequirementRebaseTargetIDs(left, right []task.PlanVerificationRequirementID) bool {
	if len(left) != len(right) {
		return false
	}
	left = append([]task.PlanVerificationRequirementID(nil), left...)
	right = append([]task.PlanVerificationRequirementID(nil), right...)
	sort.Slice(left, func(i, j int) bool { return left[i] < left[j] })
	sort.Slice(right, func(i, j int) bool { return right[i] < right[j] })
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}

func readTaskRequirementRebaseConfirmationsForPlan(ctx context.Context, tx pgx.Tx, ownerID, taskID string,
	authorizationVersion int64, current, previous *task.Plan, eventSequence int64) (map[task.PlanVerificationRequirementID]time.Time, error) {
	if ctx == nil || tx == nil || !domain.ValidUserID(ownerID) || !domain.ValidTaskID(taskID) || authorizationVersion < 1 ||
		current == nil || current.RequirementRebase == nil || previous == nil || previous.RequirementManifest == nil || eventSequence < 1 {
		return nil, domain.InvalidArgument("task_requirement_rebase_confirmation", "confirmation lookup fence is invalid")
	}
	priorDigest, err := previous.RequirementManifestDigest()
	if err != nil || priorDigest != previous.RequirementManifest.Digest {
		return nil, domain.NewError(domain.CodeInvalidState, "stored prior task requirement manifest is invalid")
	}
	currentDigest, err := current.RequirementManifestDigest()
	if err != nil || currentDigest != current.RequirementManifest.Digest {
		return nil, domain.NewError(domain.CodeInvalidState, "stored current task requirement manifest is invalid")
	}
	known := make(map[task.PlanVerificationRequirementID]task.PlanRequirementRebaseDisposition, len(current.RequirementRebase.Dispositions))
	for _, disposition := range current.RequirementRebase.Dispositions {
		known[disposition.PriorRequirementID] = disposition
	}
	rows, err := tx.Query(ctx, `SELECT DISTINCT ON (r.prior_requirement_id)
r.task_id,r.owner_id,r.task_revision,r.plan_revision,r.plan_event_sequence,r.prior_task_revision,r.prior_plan_revision,
r.prior_manifest_digest,r.current_manifest_digest,r.prior_requirement_id,r.action,r.current_requirement_ids,r.disposition_digest,
r.confirmed_by_user_id,r.confirmed_by_principal_kind,r.task_authorization_version,r.idempotency_key,r.confirmed_at,
CASE WHEN r.plan_event_sequence=$2 THEN NULL ELSE e.payload END
FROM task_requirement_rebase_confirmations r
JOIN task_events e ON e.task_id=r.task_id AND e.sequence=r.plan_event_sequence AND e.event_type='task.plan'
WHERE r.task_id=$1 AND r.plan_event_sequence<=$2 AND r.task_revision=$3 AND r.task_authorization_version=$4
ORDER BY r.prior_requirement_id,r.plan_event_sequence DESC`, taskID, eventSequence, current.TaskRevision, authorizationVersion)
	if err != nil {
		return nil, fmt.Errorf("read task requirement rebase confirmation receipts: %w", err)
	}
	defer rows.Close()
	confirmed := make(map[task.PlanVerificationRequirementID]time.Time)
	for rows.Next() {
		var value app.TaskRequirementRebaseConfirmation
		var oldDigest, newDigest, dispositionDigest, targetBytes, approvedPayload []byte
		if err := rows.Scan(&value.TaskID, &value.OwnerID, &value.TaskRevision, &value.PlanRevision,
			&value.PlanEventSequence, &value.PriorTaskRevision, &value.PriorPlanRevision,
			&oldDigest, &newDigest, &value.PriorRequirementID, &value.Action, &targetBytes,
			&dispositionDigest, &value.ConfirmedByUserID, &value.ConfirmedByPrincipalKind,
			&value.TaskAuthorizationVersion, &value.IdempotencyKey, &value.ConfirmedAt, &approvedPayload); err != nil {
			return nil, fmt.Errorf("scan task requirement rebase confirmation receipt: %w", err)
		}
		if err := decodeTaskRequirementRebaseConfirmation(&value, oldDigest, newDigest, targetBytes, dispositionDigest); err != nil {
			return nil, err
		}
		expected, exists := known[value.PriorRequirementID]
		approvedDigest, approvedRevision := currentDigest, current.Revision
		if value.PlanEventSequence != eventSequence {
			var event appTaskPlanEvent
			if len(approvedPayload) == 0 || len(approvedPayload) > 64<<10 || json.Unmarshal(approvedPayload, &event) != nil ||
				event.Plan.Validate() != nil || event.Plan.TaskRevision != current.TaskRevision ||
				event.TaskRevision != event.Plan.TaskRevision || event.PlanRevision != event.Plan.Revision ||
				event.Detail.AuthorizationVersion != authorizationVersion || event.Plan.RequirementManifest == nil {
				return nil, domain.NewError(domain.CodeInvalidState, "stored plan for task requirement decision is invalid")
			}
			if !samePlanForRequirementDecision(*current, event.Plan) {
				continue
			}
			approvedDigest, approvedRevision = event.Plan.RequirementManifest.Digest, event.Plan.Revision
		}
		if !exists || value.TaskID != taskID || value.OwnerID != ownerID || value.TaskRevision != current.TaskRevision ||
			value.PlanRevision != approvedRevision ||
			value.PriorTaskRevision != previous.TaskRevision || value.PriorPlanRevision != previous.Revision ||
			value.PriorManifestDigest != priorDigest || value.CurrentManifestDigest != approvedDigest ||
			value.Action != expected.Action || !sameTaskRequirementRebaseTargetIDs(value.CurrentRequirementIDs, expected.CurrentRequirementIDs) ||
			value.ConfirmedAt.IsZero() {
			return nil, domain.NewError(domain.CodeInvalidState, "stored task requirement rebase receipt does not match its plan")
		}
		fence := task.PlanRequirementRebaseConfirmationFence{TaskID: taskID, TaskRevision: value.TaskRevision,
			PlanRevision: value.PlanRevision, PlanEventSequence: value.PlanEventSequence,
			PriorTaskRevision: value.PriorTaskRevision, PriorPlanRevision: value.PriorPlanRevision,
			PriorManifestSHA256: priorDigest, CurrentManifestSHA256: approvedDigest,
			PriorRequirementID: value.PriorRequirementID, Action: value.Action,
			CurrentRequirementIDs: value.CurrentRequirementIDs,
			AuthorizationVersion:  value.TaskAuthorizationVersion, ActorUserID: value.ConfirmedByUserID}
		expectedDigest, err := task.RequirementRebaseDispositionDigest(fence)
		if err != nil || expectedDigest != value.DispositionDigest {
			return nil, domain.NewError(domain.CodeInvalidState, "stored task requirement rebase receipt digest is invalid")
		}
		if !validTaskRequirementConfirmationPrincipalKind(value.ConfirmedByPrincipalKind) ||
			!validProjectIdempotencyKey(value.IdempotencyKey) || value.TaskAuthorizationVersion < 1 {
			return nil, domain.NewError(domain.CodeInvalidState, "stored task requirement rebase receipt identity is invalid")
		}
		if value.TaskAuthorizationVersion == authorizationVersion {
			confirmed[value.PriorRequirementID] = value.ConfirmedAt
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate task requirement rebase confirmation receipts: %w", err)
	}
	return confirmed, nil
}

func samePlanForRequirementDecision(current, approved task.Plan) bool {
	// Plan counters, step order/status and the test command cannot change the
	// obligation the user approved. Its source, scope and typed coverage can.
	decision := func(p task.Plan) task.Plan {
		p.Revision = 0
		manifest := *p.RequirementManifest
		manifest.Digest = ""
		p.RequirementManifest = &manifest
		p.Steps = append([]task.PlanStep(nil), p.Steps...)
		sort.Slice(p.Steps, func(i, j int) bool { return p.Steps[i].ID < p.Steps[j].ID })
		for index := range p.Steps {
			step := &p.Steps[index]
			step.Status = ""
			if step.VerificationCheck != nil {
				check := *step.VerificationCheck
				check.Command = ""
				step.VerificationCheck = &check
			}
		}
		return p
	}
	return reflect.DeepEqual(decision(current), decision(approved))
}

func requireTaskRequirementRebaseConfirmationsForDispatch(ctx context.Context, tx pgx.Tx, current task.Task) error {
	if current.CurrentRevision == nil || current.Authorization.Version < 1 {
		return domain.NewError(domain.CodeConflict, "current Task requirement rebase fence is unavailable")
	}
	previous, _, err := latestTaskPlanBeforeRevision(ctx, tx, current.ID, *current.CurrentRevision)
	if err != nil {
		return err
	}
	if previous == nil {
		return nil
	}
	plan, eventSequence, err := latestTaskPlanWithSequence(ctx, tx, current.ID, *current.CurrentRevision)
	if err != nil {
		return err
	}
	if plan == nil || eventSequence < 1 || plan.TaskRevision != *current.CurrentRevision || plan.Validate() != nil {
		return domain.NewError(domain.CodeConflict, "current Task requirement plan is unavailable")
	}
	if previous.RequirementManifest == nil {
		if carries, err := taskKeepsLegacyVerification(ctx, tx, current, plan, previous); err != nil || carries {
			return err
		}
		if plan.RequirementManifest == nil {
			return domain.NewError(domain.CodeConflict, "legacy Task requirements need a confirmed current manifest")
		}
		digest, err := plan.RequirementManifestDigest()
		if err != nil || digest != plan.RequirementManifest.Digest {
			return domain.NewError(domain.CodeInvalidState, "current Task requirement manifest is invalid")
		}
		confirmation, found, err := readTaskRequirementManifestConfirmationForPlan(ctx, tx, current.OwnerID,
			current.ID, *current.CurrentRevision, plan.Revision, eventSequence, current.Authorization.Version, digest)
		if err != nil {
			return err
		}
		if !found || !confirmation.RequirementsCompleteAttested || confirmation.AttestedAt == nil {
			return domain.NewError(domain.CodeConflict, "legacy Task requirements could not be recovered from known sources")
		}
		return nil
	}
	if plan == nil || eventSequence < 1 || plan.RequirementRebase == nil ||
		validateCloudDSHTaskPlanRebaseAgainstPrevious(*plan, previous) != nil {
		return domain.NewError(domain.CodeConflict, "Task requirement rebase is missing or invalid")
	}
	confirmed, err := readTaskRequirementRebaseConfirmationsForPlan(ctx, tx, current.OwnerID, current.ID,
		current.Authorization.Version, plan, previous, eventSequence)
	if err != nil {
		return err
	}
	review, err := app.BuildTaskRequirementRebaseReview(current.ID, current.OwnerID, current.Authorization.Version,
		plan, previous, eventSequence, confirmed)
	if err != nil {
		return err
	}
	for _, disposition := range review.Dispositions {
		if disposition.RequiresConfirmation && !disposition.Confirmed {
			return domain.NewError(domain.CodeConflict, "Task requirement rebase items need explicit confirmation before dispatch")
		}
	}
	return nil
}

func decodeTaskRequirementRebaseConfirmation(value *app.TaskRequirementRebaseConfirmation,
	priorDigest, currentDigest, targetBytes, dispositionDigest []byte) error {
	if value == nil || len(priorDigest) != 32 || len(currentDigest) != 32 || len(dispositionDigest) != 32 ||
		!validTaskRequirementRebaseRequirementID(value.PriorRequirementID) ||
		(value.Action != task.PlanRequirementRebaseRedo && value.Action != task.PlanRequirementRebaseRemove) ||
		!domain.ValidUserID(value.ConfirmedByUserID) || !validTaskRequirementConfirmationPrincipalKind(value.ConfirmedByPrincipalKind) ||
		value.TaskAuthorizationVersion < 1 || !validProjectIdempotencyKey(value.IdempotencyKey) || value.ConfirmedAt.IsZero() ||
		len(targetBytes) == 0 || len(targetBytes) > 8<<10 {
		return domain.NewError(domain.CodeInvalidState, "stored task requirement rebase receipt is invalid")
	}
	if json.Unmarshal(targetBytes, &value.CurrentRequirementIDs) != nil || len(value.CurrentRequirementIDs) > task.MaxPlanRequirementRebaseItems {
		return domain.NewError(domain.CodeInvalidState, "stored task requirement rebase targets are invalid")
	}
	value.PriorManifestDigest = hex.EncodeToString(priorDigest)
	value.CurrentManifestDigest = hex.EncodeToString(currentDigest)
	value.DispositionDigest = hex.EncodeToString(dispositionDigest)
	for i, id := range value.CurrentRequirementIDs {
		if !validTaskRequirementRebaseRequirementID(id) || i > 0 && value.CurrentRequirementIDs[i-1] >= id {
			return domain.NewError(domain.CodeInvalidState, "stored task requirement rebase targets are not canonical")
		}
	}
	if value.Action == task.PlanRequirementRebaseRemove && len(value.CurrentRequirementIDs) != 0 ||
		value.Action == task.PlanRequirementRebaseRedo && len(value.CurrentRequirementIDs) == 0 {
		return domain.NewError(domain.CodeInvalidState, "stored task requirement rebase targets do not match the action")
	}
	return nil
}

func validTaskRequirementRebaseRequirementID(value task.PlanVerificationRequirementID) bool {
	raw := string(value)
	if len(raw) != 67 || raw[:3] != "rq_" {
		return false
	}
	_, err := hex.DecodeString(raw[3:])
	return err == nil
}

var _ app.TaskRequirementRebaseConfirmationStore = (*Store)(nil)
