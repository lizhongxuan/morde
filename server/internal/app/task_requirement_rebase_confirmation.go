package app

import (
	"context"
	"time"

	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
)

type TaskRequirementRebaseConfirmationInput struct {
	TaskRevision       int64
	PlanRevision       int64
	PlanEventSequence  int64
	PriorRequirementID task.PlanVerificationRequirementID
	DispositionDigest  string
	IdempotencyKey     string
}

type TaskRequirementRebaseConfirmationCommand struct {
	TaskID             string
	ActorUserID        string
	ActorPrincipalKind string
	TaskRevision       int64
	PlanRevision       int64
	PlanEventSequence  int64
	PriorRequirementID task.PlanVerificationRequirementID
	DispositionDigest  string
	IdempotencyKey     string
}

type TaskRequirementRebaseConfirmation struct {
	TaskID                   string
	OwnerID                  string
	TaskRevision             int64
	PlanRevision             int64
	PlanEventSequence        int64
	PriorTaskRevision        int64
	PriorPlanRevision        int64
	PriorManifestDigest      string
	CurrentManifestDigest    string
	PriorRequirementID       task.PlanVerificationRequirementID
	Action                   task.PlanRequirementRebaseAction
	CurrentRequirementIDs    []task.PlanVerificationRequirementID
	DispositionDigest        string
	ConfirmedByUserID        string
	ConfirmedByPrincipalKind string
	TaskAuthorizationVersion int64
	IdempotencyKey           string
	ConfirmedAt              time.Time
}

type TaskRequirementRebaseTargetReview struct {
	ID        task.PlanVerificationRequirementID `json:"id"`
	Statement string                             `json:"statement"`
}

type TaskRequirementRebaseDispositionReview struct {
	PriorRequirementID   task.PlanVerificationRequirementID  `json:"prior_requirement_id"`
	PriorStatement       string                              `json:"prior_statement"`
	Action               task.PlanRequirementRebaseAction    `json:"action"`
	CurrentRequirements  []TaskRequirementRebaseTargetReview `json:"current_requirements"`
	RequiresConfirmation bool                                `json:"requires_confirmation"`
	Confirmed            bool                                `json:"confirmed"`
	ConfirmedAt          *time.Time                          `json:"confirmed_at,omitempty"`
	DispositionDigest    string                              `json:"disposition_digest,omitempty"`
}

type TaskRequirementRebaseReview struct {
	Version               int                                      `json:"version"`
	CurrentTaskRevision   int64                                    `json:"current_task_revision"`
	CurrentPlanRevision   int64                                    `json:"current_plan_revision"`
	PlanEventSequence     int64                                    `json:"plan_event_sequence"`
	PriorTaskRevision     int64                                    `json:"prior_task_revision"`
	PriorPlanRevision     int64                                    `json:"prior_plan_revision"`
	PriorManifestDigest   string                                   `json:"prior_manifest_digest"`
	CurrentManifestDigest string                                   `json:"current_manifest_digest"`
	Dispositions          []TaskRequirementRebaseDispositionReview `json:"dispositions"`
}

type TaskRequirementRebaseConfirmationStore interface {
	ConfirmTaskRequirementRebaseDisposition(context.Context, TaskRequirementRebaseConfirmationCommand) (TaskRequirementRebaseConfirmation, error)
}

// BuildTaskRequirementRebaseReview creates the minimum review surface for a
// persisted rebase. Confirmed timestamps are supplied only after the Store
// has validated each durable receipt against the current plan event and auth
// fence.
func BuildTaskRequirementRebaseReview(taskID, actorUserID string, authorizationVersion int64, current, previous *task.Plan,
	planEventSequence int64, confirmed map[task.PlanVerificationRequirementID]time.Time) (*TaskRequirementRebaseReview, error) {
	if previous == nil || previous.RequirementManifest == nil || current == nil || current.RequirementRebase == nil {
		return nil, nil
	}
	if !domain.ValidTaskID(taskID) || !domain.ValidUserID(actorUserID) || authorizationVersion < 1 || planEventSequence < 1 ||
		current.Validate() != nil || previous.Validate() != nil || current.RequirementManifest == nil ||
		current.TaskRevision <= previous.TaskRevision {
		return nil, domain.NewError(domain.CodeInvalidState, "stored task requirement rebase review is invalid")
	}
	priorDigest, err := previous.RequirementManifestDigest()
	if err != nil || priorDigest != previous.RequirementManifest.Digest {
		return nil, domain.NewError(domain.CodeInvalidState, "stored prior task requirement manifest is invalid")
	}
	currentDigest, err := current.RequirementManifestDigest()
	if err != nil || currentDigest != current.RequirementManifest.Digest {
		return nil, domain.NewError(domain.CodeInvalidState, "stored current task requirement manifest is invalid")
	}
	rebase := current.RequirementRebase
	if rebase.PriorTaskRevision != previous.TaskRevision || rebase.PriorPlanRevision != previous.Revision ||
		rebase.PriorManifestSHA256 != priorDigest || len(rebase.Dispositions) != len(previous.RequirementManifest.Obligations) {
		return nil, domain.NewError(domain.CodeInvalidState, "stored task requirement rebase does not match its prior manifest")
	}
	priorByID := make(map[task.PlanVerificationRequirementID]task.PlanVerificationObligation, len(previous.RequirementManifest.Obligations))
	currentByID := make(map[task.PlanVerificationRequirementID]task.PlanVerificationObligation, len(current.RequirementManifest.Obligations))
	for _, item := range previous.RequirementManifest.Obligations {
		priorByID[item.ID] = item
	}
	for _, item := range current.RequirementManifest.Obligations {
		currentByID[item.ID] = item
	}
	seen := make(map[task.PlanVerificationRequirementID]struct{}, len(rebase.Dispositions))
	review := &TaskRequirementRebaseReview{Version: 1, CurrentTaskRevision: current.TaskRevision,
		CurrentPlanRevision: current.Revision, PlanEventSequence: planEventSequence,
		PriorTaskRevision: previous.TaskRevision, PriorPlanRevision: previous.Revision,
		PriorManifestDigest: priorDigest, CurrentManifestDigest: currentDigest,
		Dispositions: make([]TaskRequirementRebaseDispositionReview, 0, len(rebase.Dispositions))}
	for _, disposition := range rebase.Dispositions {
		prior, exists := priorByID[disposition.PriorRequirementID]
		if !exists {
			return nil, domain.NewError(domain.CodeInvalidState, "stored task requirement rebase references an unknown prior item")
		}
		if _, exists := seen[disposition.PriorRequirementID]; exists {
			return nil, domain.NewError(domain.CodeInvalidState, "stored task requirement rebase duplicates a prior item")
		}
		seen[disposition.PriorRequirementID] = struct{}{}
		item := TaskRequirementRebaseDispositionReview{PriorRequirementID: disposition.PriorRequirementID,
			PriorStatement: prior.Statement, Action: disposition.Action,
			CurrentRequirements: make([]TaskRequirementRebaseTargetReview, 0, len(disposition.CurrentRequirementIDs))}
		for _, targetID := range disposition.CurrentRequirementIDs {
			target, exists := currentByID[targetID]
			if !exists {
				return nil, domain.NewError(domain.CodeInvalidState, "stored task requirement rebase references an unknown current item")
			}
			item.CurrentRequirements = append(item.CurrentRequirements, TaskRequirementRebaseTargetReview{ID: targetID, Statement: target.Statement})
		}
		if disposition.Action == task.PlanRequirementRebaseRedo || disposition.Action == task.PlanRequirementRebaseRemove {
			item.RequiresConfirmation = true
			fence := task.PlanRequirementRebaseConfirmationFence{TaskID: taskID, TaskRevision: current.TaskRevision,
				PlanRevision: current.Revision, PlanEventSequence: planEventSequence,
				PriorTaskRevision: previous.TaskRevision, PriorPlanRevision: previous.Revision,
				PriorManifestSHA256: priorDigest, CurrentManifestSHA256: currentDigest,
				PriorRequirementID: disposition.PriorRequirementID, Action: disposition.Action,
				CurrentRequirementIDs: disposition.CurrentRequirementIDs,
				AuthorizationVersion:  authorizationVersion, ActorUserID: actorUserID}
			item.DispositionDigest, err = task.RequirementRebaseDispositionDigest(fence)
			if err != nil {
				return nil, domain.NewError(domain.CodeInvalidState, "stored task requirement rebase disposition is invalid")
			}
			if at, ok := confirmed[disposition.PriorRequirementID]; ok && !at.IsZero() {
				item.Confirmed = true
				confirmedAt := at
				item.ConfirmedAt = &confirmedAt
			}
		}
		review.Dispositions = append(review.Dispositions, item)
	}
	if len(seen) != len(priorByID) {
		return nil, domain.NewError(domain.CodeInvalidState, "stored task requirement rebase omits a prior item")
	}
	return review, nil
}

func (s *TaskService) ConfirmTaskRequirementRebaseDisposition(ctx context.Context, principal identity.Principal, taskID string,
	input TaskRequirementRebaseConfirmationInput) (TaskRequirementRebaseConfirmation, error) {
	if s == nil || ctx == nil {
		return TaskRequirementRebaseConfirmation{}, domain.NewError(domain.CodeInvalidArgument, "task requirement rebase confirmation request is invalid")
	}
	if err := validateTaskReadPrincipal(principal); err != nil {
		return TaskRequirementRebaseConfirmation{}, err
	}
	if !domain.ValidTaskID(taskID) || input.TaskRevision < 0 || input.PlanRevision < 1 || input.PlanEventSequence < 1 ||
		!validTaskRequirementManifestDigest(input.DispositionDigest) ||
		!validTaskRequirementRebaseID(input.PriorRequirementID) {
		return TaskRequirementRebaseConfirmation{}, domain.InvalidArgument("task_requirement_rebase_confirmation", "confirmation fence is invalid")
	}
	if err := validateIdempotencyKey(input.IdempotencyKey); err != nil {
		return TaskRequirementRebaseConfirmation{}, err
	}
	store, ok := s.store.(TaskRequirementRebaseConfirmationStore)
	if !ok {
		return TaskRequirementRebaseConfirmation{}, domain.NewError(domain.CodeUnsupported, "task requirement rebase confirmation storage is unavailable")
	}
	details, err := s.Get(ctx, principal, taskID)
	if err != nil {
		return TaskRequirementRebaseConfirmation{}, err
	}
	if details.Task.CurrentRevision == nil || details.Plan == nil || details.PlanEventSequence == nil || details.RequirementRebaseReview == nil ||
		*details.Task.CurrentRevision != input.TaskRevision || details.Plan.Revision != input.PlanRevision ||
		*details.PlanEventSequence != input.PlanEventSequence || details.RequirementRebaseReview.CurrentTaskRevision != input.TaskRevision {
		return TaskRequirementRebaseConfirmation{}, domain.NewError(domain.CodeConflict, "task requirement rebase fence is stale")
	}
	var selected *TaskRequirementRebaseDispositionReview
	for i := range details.RequirementRebaseReview.Dispositions {
		item := &details.RequirementRebaseReview.Dispositions[i]
		if item.PriorRequirementID == input.PriorRequirementID {
			selected = item
			break
		}
	}
	if selected == nil || !selected.RequiresConfirmation || selected.DispositionDigest != input.DispositionDigest {
		return TaskRequirementRebaseConfirmation{}, domain.NewError(domain.CodeConflict, "task requirement rebase disposition is stale")
	}
	return store.ConfirmTaskRequirementRebaseDisposition(ctx, TaskRequirementRebaseConfirmationCommand{
		TaskID: taskID, ActorUserID: principal.UserID, ActorPrincipalKind: string(principal.Kind),
		TaskRevision: input.TaskRevision, PlanRevision: input.PlanRevision, PlanEventSequence: input.PlanEventSequence,
		PriorRequirementID: input.PriorRequirementID, DispositionDigest: input.DispositionDigest,
		IdempotencyKey: input.IdempotencyKey,
	})
}

func validTaskRequirementRebaseID(value task.PlanVerificationRequirementID) bool {
	if len(value) != 67 || value[:3] != "rq_" {
		return false
	}
	for _, ch := range value[3:] {
		if !(ch >= '0' && ch <= '9') && !(ch >= 'a' && ch <= 'f') {
			return false
		}
	}
	return true
}
