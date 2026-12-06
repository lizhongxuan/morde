package app

import (
	"context"
	"encoding/json"
	"errors"

	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/personal"
)

type PersonalMutationCommand struct {
	MutationID   string
	ObjectType   string
	ObjectID     string
	BaseRevision int64
	Body         json.RawMessage
	Delete       bool
}

type PersonalMutationStore interface {
	ApplyPersonalMutation(context.Context, identity.Principal, personal.Mutation) (personal.MutationReceipt, error)
	GetPersonalObject(context.Context, identity.Principal, string, string) (personal.Object, error)
}

type PersonalMutationService struct {
	store                        PersonalMutationStore
	taskExperienceSourceVerifier TaskExperienceSkillSourceVerifier
}

type TaskExperienceSkillSourceVerifier interface {
	VerifySkillCandidateSource(context.Context, identity.Principal, personal.SkillCandidateSource) error
}

func NewPersonalMutationService(store PersonalMutationStore) (*PersonalMutationService, error) {
	if store == nil {
		return nil, errors.New("personal mutation store is required")
	}
	return &PersonalMutationService{store: store}, nil
}

func (s *PersonalMutationService) SetTaskExperienceSkillSourceVerifier(verifier TaskExperienceSkillSourceVerifier) error {
	if s == nil || verifier == nil {
		return domain.NewError(domain.CodeInvalidArgument, "task experience source verifier is required")
	}
	if s.taskExperienceSourceVerifier != nil && s.taskExperienceSourceVerifier != verifier {
		return domain.NewError(domain.CodeInvalidState, "task experience source verifier cannot be replaced")
	}
	s.taskExperienceSourceVerifier = verifier
	return nil
}

func (s *PersonalMutationService) ApplyPersonalMutation(ctx context.Context, principal identity.Principal, command PersonalMutationCommand) (personal.MutationReceipt, error) {
	mutation, err := s.PreparePersonalMutation(principal, command)
	if err != nil {
		return personal.MutationReceipt{}, err
	}
	if mutation.ObjectType == personal.ObjectTypeSkillCandidate && !mutation.Delete {
		mutation, err = s.authorizeSkillCandidateMutation(ctx, principal, mutation, false)
		if err != nil {
			return personal.MutationReceipt{}, err
		}
	}
	return s.store.ApplyPersonalMutation(ctx, principal, mutation)
}

func (s *PersonalMutationService) authorizeSkillCandidateMutation(ctx context.Context, principal identity.Principal,
	mutation personal.Mutation, trustedCreate bool) (personal.Mutation, error) {
	var next personal.SkillCandidateBody
	if err := json.Unmarshal(mutation.Body, &next); err != nil || personal.ValidateObjectBody(mutation.ObjectType, mutation.ObjectID, mutation.Body) != nil {
		return personal.Mutation{}, domain.NewError(domain.CodeInvalidArgument, "personal skill candidate is invalid")
	}
	var previous *personal.SkillCandidateBody
	if mutation.BaseRevision > 0 {
		object, err := s.store.GetPersonalObject(ctx, principal, personal.ObjectTypeSkillCandidate, mutation.ObjectID)
		if err != nil {
			return personal.Mutation{}, err
		}
		if object.Revision != mutation.BaseRevision {
			return personal.Mutation{}, domain.NewError(domain.CodeConflict, "personal object revision conflict")
		}
		var value personal.SkillCandidateBody
		if object.ObjectType != personal.ObjectTypeSkillCandidate || object.ObjectID != mutation.ObjectID ||
			personal.ValidateObjectBody(object.ObjectType, object.ObjectID, object.Body) != nil || json.Unmarshal(object.Body, &value) != nil {
			return personal.Mutation{}, domain.NewError(domain.CodeInternal, "stored personal skill candidate is invalid")
		}
		previous = &value
	}

	if trustedCreate {
		if previous != nil || next.Status != personal.SkillCandidatePending || next.Source == nil {
			return personal.Mutation{}, domain.NewError(domain.CodeForbidden, "task experience candidates must be new, sourced, and inactive")
		}
	} else if previous == nil && next.Source != nil {
		return personal.Mutation{}, domain.NewError(domain.CodeForbidden, "Task source identity can only be set by the task candidate action")
	}
	if previous != nil && previous.Source != nil {
		if next.Source == nil || *next.Source != *previous.Source {
			return personal.Mutation{}, domain.NewError(domain.CodeForbidden, "Task source identity cannot be changed or removed")
		}
	}
	if next.Source == nil {
		if trustedCreate {
			return personal.Mutation{}, domain.NewError(domain.CodeForbidden, "task experience candidate source is required")
		}
		return mutation, nil
	}
	if s.taskExperienceSourceVerifier == nil {
		return personal.Mutation{}, domain.NewError(domain.CodeForbidden, "task experience source verification is unavailable")
	}
	// Disabling an already active skill must remain possible after its Task
	// source expires or changes. It preserves provenance and only moves status
	// back to candidate; any later activation must pass verification again.
	disabling := previous != nil && previous.Status == personal.SkillCandidateActive &&
		next.Status == personal.SkillCandidatePending && next.Scope == previous.Scope && next.Name == previous.Name &&
		next.Description == previous.Description && next.Content == previous.Content
	if !disabling {
		if err := s.taskExperienceSourceVerifier.VerifySkillCandidateSource(ctx, principal, *next.Source); err != nil {
			return personal.Mutation{}, err
		}
	}
	mutation.TaskExperienceSourceVerified = true
	return mutation, nil
}

func (s *PersonalMutationService) createTaskExperienceSkillCandidate(ctx context.Context, principal identity.Principal,
	command PersonalMutationCommand) (personal.Object, error) {
	mutation, err := s.PreparePersonalMutation(principal, command)
	if err != nil {
		return personal.Object{}, err
	}
	if mutation.ObjectType != personal.ObjectTypeSkillCandidate || mutation.Delete {
		return personal.Object{}, domain.NewError(domain.CodeInvalidArgument, "task experience candidate mutation is invalid")
	}
	mutation, err = s.authorizeSkillCandidateMutation(ctx, principal, mutation, true)
	if err != nil {
		return personal.Object{}, err
	}
	if _, err := s.store.ApplyPersonalMutation(ctx, principal, mutation); err != nil {
		return personal.Object{}, err
	}
	return s.store.GetPersonalObject(ctx, principal, personal.ObjectTypeSkillCandidate, mutation.ObjectID)
}

func (s *PersonalMutationService) VerifyTaskExperienceSkillSource(ctx context.Context, principal identity.Principal,
	source personal.SkillCandidateSource) error {
	if s == nil || s.taskExperienceSourceVerifier == nil {
		return domain.NewError(domain.CodeForbidden, "task experience source verification is unavailable")
	}
	return s.taskExperienceSourceVerifier.VerifySkillCandidateSource(ctx, principal, source)
}

// PreparePersonalMutation applies the same identity, content, and idempotency
// checks as ApplyPersonalMutation before a caller commits the mutation with
// another durable operation in its own transaction.
func (s *PersonalMutationService) PreparePersonalMutation(principal identity.Principal, command PersonalMutationCommand) (personal.Mutation, error) {
	if principal.Kind != identity.KindSession && principal.Kind != identity.KindClient {
		return personal.Mutation{}, domain.NewError(domain.CodeForbidden, "portal session required")
	}
	if err := validatePrincipal(principal); err != nil {
		return personal.Mutation{}, err
	}
	mutation := personal.Mutation{
		OwnerID: principal.UserID, MutationID: command.MutationID, ObjectType: command.ObjectType,
		ObjectID: command.ObjectID, BaseRevision: command.BaseRevision,
		Body: append(json.RawMessage(nil), command.Body...), Delete: command.Delete,
	}
	if err := personal.ValidateMutation(mutation); err != nil {
		return personal.Mutation{}, err
	}
	requestHash, err := personal.HashMutationContent(mutation)
	if err != nil {
		return personal.Mutation{}, err
	}
	mutation.RequestHash = requestHash
	return mutation, nil
}

func (s *PersonalMutationService) GetPersonalObject(ctx context.Context, principal identity.Principal, objectType, objectID string) (personal.Object, error) {
	if principal.Kind != identity.KindSession && principal.Kind != identity.KindClient {
		return personal.Object{}, domain.NewError(domain.CodeForbidden, "portal session required")
	}
	if err := validatePrincipal(principal); err != nil {
		return personal.Object{}, err
	}
	if err := personal.ValidateObjectIdentifier(objectType, objectID); err != nil {
		return personal.Object{}, err
	}
	return s.store.GetPersonalObject(ctx, principal, objectType, objectID)
}
