package app

import (
	"context"
	"time"

	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
)

// TaskExperienceScope and TaskExperienceEvidence are shared only with the
// persistence adapter for the disconnected, opt-in shadow harness.
type TaskExperienceScope = taskExperienceScope
type TaskExperienceEvidence = taskExperienceEvidence
type TaskExperienceRecord = taskExperienceCandidate

type TaskExperienceShadowStore interface {
	SaveTaskExperienceShadow(context.Context, TaskExperienceRecord) (bool, error)
	LoadTaskExperienceShadow(context.Context, TaskExperienceScope, TaskExperienceEvidence) (TaskExperienceRecord, bool, error)
	RetireTaskExperienceShadow(context.Context, TaskExperienceScope, TaskExperienceEvidence, int64, bool) (bool, error)
}

// TaskExperienceShadow is not wired into DSH or the public API. Explicit
// opt-in enables the separate offline harness only; history remains unchanged.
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
	if !s.eligible(ctx, principal, scope) || !domain.ValidTaskID(taskID) {
		return TaskExperienceRecord{}, false, nil
	}
	details, err := s.source.readTaskExperienceDetails(ctx, principal, taskID, scope)
	if err != nil {
		return TaskExperienceRecord{}, false, err
	}
	entry, ok := newTaskExperienceCandidate(details, scope, claimID, time.Now().UTC())
	if !ok || entry.Evidence.TaskID != taskID {
		return TaskExperienceRecord{}, false, nil
	}
	ok, err = s.store.SaveTaskExperienceShadow(ctx, entry)
	if err != nil || !ok {
		return TaskExperienceRecord{}, false, err
	}
	return entry, true, nil
}

// Recall accepts one semantic selection from the offline experiment. The
// production harness neither selects these references nor receives this text.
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
