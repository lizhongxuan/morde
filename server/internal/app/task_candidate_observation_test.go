package app

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
)

type taskCandidateObservationStoreFake struct {
	command        TaskCandidateObservationCommand
	observerID     string
	installationID string
	tokenID        string
	taskID         string
	taskRevision   int64
	planRevision   int64
	result         TaskCandidateObservation
	created        bool
	observations   []TaskCandidateObservation
	recordErr      error
	readErr        error
	recordCalls    int
	readCalls      int
}

func (s *taskCandidateObservationStoreFake) RecordCandidateObservation(_ context.Context,
	command TaskCandidateObservationCommand) (TaskCandidateObservation, bool, error) {
	s.recordCalls++
	s.command = command
	return s.result, s.created, s.recordErr
}

func (s *taskCandidateObservationStoreFake) ReadCurrentCandidateObservations(_ context.Context, observerID, installationID,
	tokenID, taskID string, taskRevision, planRevision int64) ([]TaskCandidateObservation, error) {
	s.readCalls++
	s.observerID, s.installationID, s.tokenID, s.taskID = observerID, installationID, tokenID, taskID
	s.taskRevision, s.planRevision = taskRevision, planRevision
	return s.observations, s.readErr
}

func TestTaskCandidateObservationServiceBindsAuthenticatedClientIdentity(t *testing.T) {
	store := &taskCandidateObservationStoreFake{result: TaskCandidateObservation{ID: 12}, created: true}
	service, err := NewTaskCandidateObservationService(store)
	if err != nil {
		t.Fatalf("create service: %v", err)
	}
	principal := taskCandidateObservationTestPrincipal()
	request := taskCandidateObservationTestRequest()
	result, created, err := service.RecordCandidateObservation(context.Background(), principal, request)
	if err != nil || !created || result.ID != 12 || store.recordCalls != 1 {
		t.Fatalf("record result=%+v created=%t calls=%d err=%v", result, created, store.recordCalls, err)
	}
	if store.command.ObserverID != principal.UserID || store.command.ClientInstallationID != principal.ClientInstallationID ||
		store.command.SessionTokenID != principal.TokenID || store.command.Request != request {
		t.Fatalf("store command did not bind authenticated identity and caller statement: %+v", store.command)
	}
	encodedRequest := taskCandidateObservationTestJSON(t, request)
	if strings.Contains(encodedRequest, "manifest_sha256") || strings.Contains(encodedRequest, "candidate_digest") {
		t.Fatalf("candidate identity must be server-derived from the request: %s", encodedRequest)
	}

	store.observations = []TaskCandidateObservation{{ID: 12}}
	got, err := service.ReadCurrentCandidateObservations(context.Background(), principal, request.TaskID,
		request.TaskRevision, request.PlanRevision)
	if err != nil || len(got) != 1 || store.readCalls != 1 || store.observerID != principal.UserID ||
		store.installationID != principal.ClientInstallationID || store.tokenID != principal.TokenID ||
		store.taskID != request.TaskID || store.taskRevision != request.TaskRevision || store.planRevision != request.PlanRevision {
		t.Fatalf("read result=%+v read identity=%+v err=%v", got, store, err)
	}
}

func TestTaskCandidateObservationServiceRejectsNonInstalledSessionAndUntrustedEvidenceLocator(t *testing.T) {
	store := &taskCandidateObservationStoreFake{}
	service, err := NewTaskCandidateObservationService(store)
	if err != nil {
		t.Fatalf("create service: %v", err)
	}
	principal := taskCandidateObservationTestPrincipal()
	principal.ClientInstallationID = ""
	if _, _, err := service.RecordCandidateObservation(context.Background(), principal, taskCandidateObservationTestRequest()); domain.CodeOf(err) != domain.CodeUnauthenticated {
		t.Fatalf("missing client installation error = %v, want unauthenticated", err)
	}

	for _, ref := range []TaskCandidateObservationEvidenceRef{
		{Kind: "url", ID: "https://example.invalid/evidence"},
		{Kind: TaskCandidateObservationEvidenceArtifact, ID: "../../etc/passwd"},
		{Kind: TaskCandidateObservationEvidenceStep, ID: "s1234567/../../tmp"},
	} {
		request := taskCandidateObservationTestRequest()
		request.EvidenceRef = ref
		if err := ValidateTaskCandidateObservationRequest(request); domain.CodeOf(err) != domain.CodeInvalidArgument {
			t.Errorf("untrusted evidence ref %+v error = %v, want invalid argument", ref, err)
		}
	}
	if store.recordCalls != 0 {
		t.Fatalf("invalid inputs reached Store %d times", store.recordCalls)
	}
}

func TestValidateTaskCandidateObservationRequestBoundsStatementsAndTypedEvidence(t *testing.T) {
	request := taskCandidateObservationTestRequest()
	if err := ValidateTaskCandidateObservationRequest(request); err != nil {
		t.Fatalf("valid request: %v", err)
	}
	invalid := []TaskCandidateObservationRequest{
		func() TaskCandidateObservationRequest { v := request; v.ClientEventID = " event-1"; return v }(),
		func() TaskCandidateObservationRequest { v := request; v.Surface = "pc\nwindow"; return v }(),
		func() TaskCandidateObservationRequest {
			v := request
			v.ClientBuildIdentity = "build identity with spaces"
			return v
		}(),
		func() TaskCandidateObservationRequest {
			v := request
			v.InputAction = strings.Repeat("x", maxTaskCandidateObservationText+1)
			return v
		}(),
		func() TaskCandidateObservationRequest { v := request; v.ObservedResult = "verified"; return v }(),
		func() TaskCandidateObservationRequest {
			v := request
			v.RequirementID = "rq_not-a-canonical-id"
			return v
		}(),
	}
	for _, candidate := range invalid {
		if err := ValidateTaskCandidateObservationRequest(candidate); domain.CodeOf(err) != domain.CodeInvalidArgument {
			t.Errorf("invalid request %+v error = %v, want invalid argument", candidate, err)
		}
	}
}

func taskCandidateObservationTestPrincipal() identity.Principal {
	return identity.Principal{UserID: "u1234567", Role: identity.RoleUser, Kind: identity.KindSession,
		TokenID: "t1234567", ClientInstallationID: "i1234567"}
}

func taskCandidateObservationTestRequest() TaskCandidateObservationRequest {
	return TaskCandidateObservationRequest{TaskID: "q1234567", TaskRevision: 3, PlanRevision: 2,
		RequirementID: task.PlanVerificationRequirementID("rq_" + strings.Repeat("a", 64)), ClientEventID: "event-0001",
		ClientBuildIdentity: "commit:0123456789abcdef0123456789abcdef01234567",
		Surface:             "morde-pc/task-outcome", InputAction: "Open the candidate output", ExpectedPostcondition: "The saved outcome is visible",
		ObservedResult: TaskCandidateObservationPass,
		EvidenceRef:    TaskCandidateObservationEvidenceRef{Kind: TaskCandidateObservationEvidenceStep, ID: "s1234567"}}
}

func taskCandidateObservationTestJSON(t *testing.T, value any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal test value: %v", err)
	}
	return string(encoded)
}
