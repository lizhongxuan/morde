package app

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/personal"
)

type taskExperienceCandidateTaskStub struct {
	details TaskDetails
	err     error
}

func (s *taskExperienceCandidateTaskStub) Get(context.Context, identity.Principal, string) (TaskDetails, error) {
	return s.details, s.err
}

type taskExperienceCandidateShadowStub struct {
	entry  TaskExperienceRecord
	method string
	ok     bool
	err    error
	calls  int
}

func (s *taskExperienceCandidateShadowStub) CaptureVerified(_ context.Context, _ identity.Principal, scope TaskExperienceScope,
	taskID, claimID string) (TaskExperienceRecord, string, bool, error) {
	s.calls++
	if s.err != nil || !s.ok || s.entry.Scope != scope || s.entry.Evidence.TaskID != taskID || s.entry.Evidence.ClaimID != claimID {
		return TaskExperienceRecord{}, "", false, s.err
	}
	return s.entry, s.method, true, nil
}

type taskExperienceCandidateMutationStore struct {
	objects   map[string]personal.Object
	mutations []personal.Mutation
}

func (s *taskExperienceCandidateMutationStore) ApplyPersonalMutation(_ context.Context, _ identity.Principal,
	mutation personal.Mutation) (personal.MutationReceipt, error) {
	s.mutations = append(s.mutations, mutation)
	var body personal.SkillCandidateBody
	if err := json.Unmarshal(mutation.Body, &body); err != nil {
		return personal.MutationReceipt{}, err
	}
	if s.objects == nil {
		s.objects = make(map[string]personal.Object)
	}
	s.objects[mutation.ObjectType+"/"+mutation.ObjectID] = personal.Object{
		ObjectType: mutation.ObjectType, ObjectID: mutation.ObjectID, Revision: mutation.BaseRevision + 1,
		Body: append(json.RawMessage(nil), mutation.Body...),
	}
	return personal.MutationReceipt{ObjectType: mutation.ObjectType, ObjectID: mutation.ObjectID, ResultRevision: mutation.BaseRevision + 1}, nil
}

func (s *taskExperienceCandidateMutationStore) GetPersonalObject(_ context.Context, _ identity.Principal,
	objectType, objectID string) (personal.Object, error) {
	object, ok := s.objects[objectType+"/"+objectID]
	if !ok {
		return personal.Object{}, domain.NewError(domain.CodeNotFound, "personal object not found")
	}
	return object, nil
}

type taskExperienceSourceVerifierStub struct {
	calls  int
	source personal.SkillCandidateSource
	err    error
}

func (s *taskExperienceSourceVerifierStub) VerifySkillCandidateSource(_ context.Context, _ identity.Principal,
	source personal.SkillCandidateSource) error {
	s.calls++
	s.source = source
	return s.err
}

func taskExperienceSkillPrincipal() identity.Principal {
	return identity.Principal{UserID: "u1234567", Role: identity.RoleUser, Kind: identity.KindSession, TokenID: "t1234567"}
}

func taskExperienceSkillSource() personal.SkillCandidateSource {
	return personal.SkillCandidateSource{Kind: personal.SkillCandidateSourceTaskValidationResult, TaskID: "q1234567",
		ConversationID: "c1234567", TaskRevision: 2, ResultSequence: 12,
		ResultSHA256: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		MessageID:    "m1234567", ClaimID: "method", ShadowVersion: 1}
}

func TestTaskExperienceSkillCandidateCreateUsesCurrentVerifiedTaskAndStaysPending(t *testing.T) {
	ctx := context.Background()
	principal := taskExperienceSkillPrincipal()
	scope := TaskExperienceScope{AccountID: principal.UserID, ConversationID: "c1234567"}
	details := taskExperienceFixture(time.Now().UTC(), scope, "Compare the original event dates.")
	evidence, method, valid := taskExperienceSource(details, scope, "method", time.Now().UTC())
	if !valid {
		t.Fatal("test task fixture is not a valid verified result")
	}
	shadow := &taskExperienceCandidateShadowStub{entry: TaskExperienceRecord{Scope: scope, Evidence: evidence, Version: 1,
		ExpiresAt: details.Task.FinishedAt.Add(taskExperienceMaxAge)}, method: method, ok: true}
	store := &taskExperienceCandidateMutationStore{objects: make(map[string]personal.Object)}
	personalService, err := NewPersonalMutationService(store)
	if err != nil {
		t.Fatal(err)
	}
	verifier := &taskExperienceSourceVerifierStub{}
	if err := personalService.SetTaskExperienceSkillSourceVerifier(verifier); err != nil {
		t.Fatal(err)
	}
	service, err := NewTaskExperienceSkillCandidateService(&taskExperienceCandidateTaskStub{details: details}, shadow, personalService)
	if err != nil {
		t.Fatal(err)
	}
	object, err := service.CreateCandidate(ctx, principal, details.Task.ID, "method", "candidate-create-1")
	if err != nil {
		t.Fatalf("create candidate: %v", err)
	}
	var body personal.SkillCandidateBody
	if json.Unmarshal(object.Body, &body) != nil || body.Status != personal.SkillCandidatePending || body.Source == nil ||
		*body.Source != (personal.SkillCandidateSource{Kind: personal.SkillCandidateSourceTaskValidationResult,
			TaskID: evidence.TaskID, ConversationID: scope.ConversationID, TaskRevision: evidence.TaskRevision,
			ResultSequence: evidence.ResultSequence, ResultSHA256: evidence.ResultSHA256, MessageID: evidence.MessageID,
			ClaimID: evidence.ClaimID, ShadowVersion: 1}) || body.Content != method {
		t.Fatalf("candidate was not server-derived and pending: %+v", body)
	}
	if len(store.mutations) != 1 || !store.mutations[0].TaskExperienceSourceVerified ||
		store.mutations[0].ObjectID != object.ObjectID || verifier.calls != 1 || shadow.calls != 1 {
		t.Fatalf("trusted create boundary: mutations=%+v verifier calls=%d capture calls=%d", store.mutations, verifier.calls, shadow.calls)
	}
}

func TestTaskExperienceSkillCandidateRejectsProjectOrUnverifiedTask(t *testing.T) {
	principal := taskExperienceSkillPrincipal()
	scope := TaskExperienceScope{AccountID: principal.UserID, ConversationID: "c1234567"}
	details := taskExperienceFixture(time.Now().UTC(), scope, "Compare the dates.")
	for _, test := range []struct {
		name    string
		mutate  func(*TaskDetails, *taskExperienceCandidateShadowStub)
		wantErr domain.ErrorCode
	}{
		{name: "project task", mutate: func(details *TaskDetails, _ *taskExperienceCandidateShadowStub) {
			details.Task.ProjectID = "j1234567"
		}, wantErr: domain.CodeForbidden},
		{name: "validation not current", mutate: func(_ *TaskDetails, shadow *taskExperienceCandidateShadowStub) {
			shadow.ok = false
		}, wantErr: domain.CodeConflict},
		{name: "source read failed", mutate: func(_ *TaskDetails, shadow *taskExperienceCandidateShadowStub) {
			shadow.err = errors.New("source read unavailable")
		}, wantErr: domain.CodeInternal},
	} {
		t.Run(test.name, func(t *testing.T) {
			details := details
			shadow := &taskExperienceCandidateShadowStub{entry: TaskExperienceRecord{Scope: scope,
				Evidence: TaskExperienceEvidence{TaskID: details.Task.ID, ClaimID: "method"}, Version: 1}, method: "Compare the dates.", ok: true}
			test.mutate(&details, shadow)
			store := &taskExperienceCandidateMutationStore{objects: make(map[string]personal.Object)}
			personalService, _ := NewPersonalMutationService(store)
			service, _ := NewTaskExperienceSkillCandidateService(&taskExperienceCandidateTaskStub{details: details}, shadow, personalService)
			_, err := service.CreateCandidate(context.Background(), principal, details.Task.ID, "method", "candidate-create-2")
			if domain.CodeOf(err) != test.wantErr || len(store.mutations) != 0 {
				t.Fatalf("candidate error=%v mutations=%d, want %q and no write", err, len(store.mutations), test.wantErr)
			}
		})
	}
}
func TestPersonalMutationRejectsTaskSourceForgeryStrippingAndStaleActivation(t *testing.T) {
	principal := taskExperienceSkillPrincipal()
	source := taskExperienceSkillSource()
	makeBody := func(status string, withSource bool) json.RawMessage {
		body := personal.SkillCandidateBody{Scope: "personal", Status: status, Name: "Task method",
			Description: "Review verified method", Content: "Compare the original event dates."}
		if withSource {
			body.Source = &source
		}
		encoded, _ := json.Marshal(body)
		return encoded
	}
	stored := personal.Object{ObjectType: personal.ObjectTypeSkillCandidate, ObjectID: "sk_0123abcd", Revision: 1,
		Body: makeBody(personal.SkillCandidateValidated, true)}
	for _, test := range []struct {
		name      string
		body      json.RawMessage
		verifier  error
		wantCode  domain.ErrorCode
		wantCalls int
	}{
		{name: "forged source on create", body: makeBody(personal.SkillCandidatePending, true), wantCode: domain.CodeForbidden},
		{name: "source stripped", body: makeBody(personal.SkillCandidateValidated, false), wantCode: domain.CodeForbidden},
		{name: "source changed", body: func() json.RawMessage {
			changed := source
			changed.TaskID = "q8765432"
			body := personal.SkillCandidateBody{Scope: "personal", Status: personal.SkillCandidateValidated, Name: "Task method", Description: "Review verified method", Content: "Compare the original event dates.", Source: &changed}
			encoded, _ := json.Marshal(body)
			return encoded
		}(), wantCode: domain.CodeForbidden},
		{name: "source stale before activation", body: makeBody(personal.SkillCandidateActive, true), verifier: domain.NewError(domain.CodeConflict, "stale source"), wantCode: domain.CodeConflict, wantCalls: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			objects := map[string]personal.Object{"skill_candidate/sk_0123abcd": stored}
			store := &personalMutationStoreStub{objects: objects}
			service, _ := NewPersonalMutationService(store)
			verifier := &taskExperienceSourceVerifierStub{err: test.verifier}
			_ = service.SetTaskExperienceSkillSourceVerifier(verifier)
			baseRevision := int64(1)
			if test.name == "forged source on create" {
				baseRevision = 0
			}
			_, err := service.ApplyPersonalMutation(context.Background(), principal, PersonalMutationCommand{
				MutationID: "source-boundary-" + map[string]string{"forged source on create": "create", "source stripped": "strip", "source changed": "change", "source stale before activation": "stale"}[test.name],
				ObjectType: personal.ObjectTypeSkillCandidate, ObjectID: stored.ObjectID, BaseRevision: baseRevision, Body: test.body,
			})
			if domain.CodeOf(err) != test.wantCode || store.calls != 0 || verifier.calls != test.wantCalls {
				t.Fatalf("error=%v store calls=%d verifier calls=%d; want %q, 0, %d", err, store.calls, verifier.calls, test.wantCode, test.wantCalls)
			}
		})
	}
}
