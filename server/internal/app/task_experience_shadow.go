package app

import (
	"context"
	"time"

	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/personal"
)

// TaskExperienceScope and TaskExperienceEvidence bind source references used
// by the persistence adapter, candidate service, and Skill source verifier.
type TaskExperienceScope = taskExperienceScope
type TaskExperienceEvidence = taskExperienceEvidence
type TaskExperienceRecord = taskExperienceCandidate

type TaskExperienceShadowStore interface {
	SaveTaskExperienceShadow(context.Context, TaskExperienceRecord) (bool, error)
	LoadTaskExperienceShadow(context.Context, TaskExperienceScope, TaskExperienceEvidence) (TaskExperienceRecord, bool, error)
	RetireTaskExperienceShadow(context.Context, TaskExperienceScope, TaskExperienceEvidence, int64, bool) (bool, error)
}

// TaskExperienceShadow stores and revalidates source references. It does not
// automatically recall experience or inject Task process into DSH context.
// A user may explicitly turn a published, validated result into a Skill
// candidate; only an explicitly activated Skill is delivered through the
// existing nanomuse_skill_read path, with its source checked again per read.
type TaskExperienceShadow struct {
	source  taskExperienceTaskReader
	store   TaskExperienceShadowStore
	enabled bool
}

func NewTaskExperienceShadow(source *TaskService, store TaskExperienceShadowStore, optIn bool) *TaskExperienceShadow {
	return &TaskExperienceShadow{source: source, store: store, enabled: optIn && source != nil && store != nil}
}

func (s *TaskExperienceShadow) eligible(ctx context.Context, principal identity.Principal, scope TaskExperienceScope) bool {
	return s != nil && s.enabled && ctx != nil && ctx.Err() == nil && principal.UserID == scope.AccountID &&
		domain.ValidTokenID(principal.TokenID) &&
		(principal.Kind == identity.KindClient || principal.Kind == identity.KindSession) &&
		validateTaskReadPrincipal(principal) == nil
}

func (s *TaskExperienceShadow) Capture(ctx context.Context, principal identity.Principal,
	scope TaskExperienceScope, taskID, claimID string) (TaskExperienceRecord, bool, error) {
	entry, _, ok, err := s.CaptureVerified(ctx, principal, scope, taskID, claimID)
	return entry, ok, err
}

// CaptureVerified saves the reference after an authorized Task/chat read and
// also returns the exact bounded method passage used to create a candidate.
func (s *TaskExperienceShadow) CaptureVerified(ctx context.Context, principal identity.Principal,
	scope TaskExperienceScope, taskID, claimID string) (TaskExperienceRecord, string, bool, error) {
	if !s.eligible(ctx, principal, scope) || !domain.ValidTaskID(taskID) {
		return TaskExperienceRecord{}, "", false, nil
	}
	details, err := s.source.readTaskExperienceDetails(ctx, principal, taskID, scope)
	if err != nil {
		return TaskExperienceRecord{}, "", false, err
	}
	now := time.Now().UTC()
	evidence, method, ok := taskExperienceSource(details, scope, claimID, now)
	if !ok || evidence.TaskID != taskID || details.Task.FinishedAt == nil {
		return TaskExperienceRecord{}, "", false, nil
	}
	entry := TaskExperienceRecord{Scope: scope, Evidence: evidence, Version: 1,
		ExpiresAt: details.Task.FinishedAt.Add(taskExperienceMaxAge)}
	saved, err := s.store.SaveTaskExperienceShadow(ctx, entry)
	if err != nil {
		return TaskExperienceRecord{}, "", false, err
	}
	if !saved {
		// Candidate creation can be retried after a lost response. Reuse an
		// exact active record, but never infer success from a conflicting row.
		stored, exists, loadErr := s.store.LoadTaskExperienceShadow(ctx, scope, entry.Evidence)
		if loadErr != nil || !exists || stored.Scope != entry.Scope || stored.Evidence != entry.Evidence ||
			stored.Version != entry.Version || stored.ExpiresAt.Before(time.Now().UTC()) {
			return TaskExperienceRecord{}, "", false, loadErr
		}
		entry = stored
	}
	return entry, method, true, nil
}

// VerifySkillCandidateSource re-reads both the current published Task result
// and its active shadow reference. The personal source is constrained to the
// account's non-project conversation.
func (s *TaskExperienceShadow) VerifySkillCandidateSource(ctx context.Context, principal identity.Principal,
	source personal.SkillCandidateSource) error {
	if !personal.ValidSkillCandidateSource(source) || !s.eligible(ctx, principal, TaskExperienceScope{
		AccountID: principal.UserID, ConversationID: source.ConversationID,
	}) {
		return domain.NewError(domain.CodeForbidden, "task experience source is unavailable")
	}
	evidence := TaskExperienceEvidence{
		TaskID: source.TaskID, TaskRevision: source.TaskRevision, ResultSequence: source.ResultSequence,
		ResultSHA256: source.ResultSHA256, MessageID: source.MessageID, ClaimID: source.ClaimID,
	}
	_, ok, err := s.Recall(ctx, principal, TaskExperienceScope{
		AccountID: principal.UserID, ConversationID: source.ConversationID,
	}, []TaskExperienceEvidence{evidence}, source.ShadowVersion)
	if err != nil {
		return err
	}
	if !ok {
		return domain.NewError(domain.CodeForbidden, "task experience source is no longer current")
	}
	return nil
}

// Recall resolves one exact selected reference and rechecks the live Task
// result. It is never run as automatic retrieval; Skill source verification
// may use it and discard the returned text.
func (s *TaskExperienceShadow) Recall(ctx context.Context, principal identity.Principal, scope TaskExperienceScope,
	selections []TaskExperienceEvidence, selectedVersion int64) (string, bool, error) {
	if !s.eligible(ctx, principal, scope) || len(selections) != 1 || selectedVersion < 1 {
		return "", false, nil
	}
	entry, ok, err := s.store.LoadTaskExperienceShadow(ctx, scope, selections[0])
	if err != nil || !ok {
		return "", false, err
	}
	method, ok := readTaskExperienceCandidate(ctx, s.source, principal, []taskExperienceCandidate{entry}, scope,
		selectedVersion, time.Now().UTC())
	if !ok {
		return "", false, nil
	}
	// A concurrent revoke cannot be hidden by the earlier task/chat fetch.
	fresh, stillCurrent, err := s.store.LoadTaskExperienceShadow(ctx, scope, selections[0])
	if err != nil || !stillCurrent || fresh.Version != entry.Version || fresh != entry {
		return "", false, err
	}
	return method, true, nil
}

// Retire keeps a reference-only tombstone and increments its version. It also
// works after the source is no longer readable, so a user can revoke reuse
// without asking the system to open the old content again.
func (s *TaskExperienceShadow) Retire(ctx context.Context, principal identity.Principal, scope TaskExperienceScope,
	evidence TaskExperienceEvidence, version int64, superseded bool) (bool, error) {
	if !s.eligible(ctx, principal, scope) || version < 1 {
		return false, nil
	}
	return s.store.RetireTaskExperienceShadow(ctx, scope, evidence, version, superseded)
}
