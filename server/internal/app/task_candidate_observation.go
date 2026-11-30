package app

import (
	"context"
	"strings"
	"time"
	"unicode/utf8"

	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
)

const (
	TaskCandidateObservationSourceClient    = "user_client_observation"
	TaskCandidateObservationBuildUnverified = "client_reported_unverified"
	maxTaskCandidateObservationEventID      = 128
	maxTaskCandidateObservationSurface      = 128
	maxTaskCandidateObservationText         = 2048
)

type TaskCandidateObservationResult string

const (
	TaskCandidateObservationPass         TaskCandidateObservationResult = "pass"
	TaskCandidateObservationFail         TaskCandidateObservationResult = "fail"
	TaskCandidateObservationInconclusive TaskCandidateObservationResult = "inconclusive"
)

type TaskCandidateObservationEvidenceKind string

const (
	TaskCandidateObservationEvidenceArtifact TaskCandidateObservationEvidenceKind = "artifact"
	TaskCandidateObservationEvidenceStep     TaskCandidateObservationEvidenceKind = "step"
)

// TaskCandidateObservationEvidenceRef is a typed pointer into the current
// Task record. It deliberately has no URL, filesystem path, or free-form
// locator field.
type TaskCandidateObservationEvidenceRef struct {
	Kind TaskCandidateObservationEvidenceKind `json:"kind"`
	ID   string                               `json:"id"`
}

// TaskCandidateObservationRequest contains an observer's bounded statement
// about one requirement on one Task and plan revision. Candidate Workspace
// identity is resolved by Store and must never be accepted from the client.
type TaskCandidateObservationRequest struct {
	TaskID                string                              `json:"task_id"`
	TaskRevision          int64                               `json:"task_revision"`
	PlanRevision          int64                               `json:"plan_revision"`
	RequirementID         task.PlanVerificationRequirementID  `json:"requirement_id"`
	ClientEventID         string                              `json:"client_event_id"`
	ClientBuildIdentity   string                              `json:"client_build_identity"`
	Surface               string                              `json:"surface"`
	InputAction           string                              `json:"input_action"`
	ExpectedPostcondition string                              `json:"expected_postcondition"`
	ObservedResult        TaskCandidateObservationResult      `json:"observed_result"`
	EvidenceRef           TaskCandidateObservationEvidenceRef `json:"evidence_ref"`
}

// TaskCandidateObservationCommand adds identity derived from the authenticated
// request context. Candidate identity and source kind remain Store-owned.
type TaskCandidateObservationCommand struct {
	Request              TaskCandidateObservationRequest
	ObserverID           string
	ClientInstallationID string
	SessionTokenID       string
}

// TaskCandidateObservation is a durable user/client assertion, not a trusted
// runner receipt or a server verification verdict.
type TaskCandidateObservation struct {
	ID                        int64
	TaskID                    string
	OwnerID                   string
	ObserverID                string
	ClientInstallationID      string
	ClientPlatform            string
	TaskRevision              int64
	PlanRevision              int64
	RequirementID             task.PlanVerificationRequirementID
	RequirementManifestSHA256 string
	WorkspaceID               string
	WorkspaceRevision         int64
	WorkspaceManifestSHA256   string
	ClientEventID             string
	ClientBuildIdentity       string
	ClientBuildIdentityStatus string
	Surface                   string
	InputAction               string
	ExpectedPostcondition     string
	ObservedResult            TaskCandidateObservationResult
	EvidenceRef               TaskCandidateObservationEvidenceRef
	Source                    string
	ObservedAt                time.Time
}

type TaskCandidateObservationStore interface {
	RecordCandidateObservation(context.Context, TaskCandidateObservationCommand) (TaskCandidateObservation, bool, error)
	ReadCurrentCandidateObservations(context.Context, string, string, string, string, int64, int64) ([]TaskCandidateObservation, error)
}

type TaskCandidateObservationService struct {
	store TaskCandidateObservationStore
}

func NewTaskCandidateObservationService(store TaskCandidateObservationStore) (*TaskCandidateObservationService, error) {
	if store == nil {
		return nil, domain.NewError(domain.CodeInvalidArgument, "task candidate observation store is required")
	}
	return &TaskCandidateObservationService{store: store}, nil
}

func (s *TaskCandidateObservationService) RecordCandidateObservation(ctx context.Context, principal identity.Principal,
	request TaskCandidateObservationRequest) (TaskCandidateObservation, bool, error) {
	if s == nil || s.store == nil || ctx == nil {
		return TaskCandidateObservation{}, false, domain.NewError(domain.CodeInvalidArgument, "task candidate observation service is unavailable")
	}
	if err := validateTaskCandidateObservationPrincipal(principal); err != nil {
		return TaskCandidateObservation{}, false, err
	}
	if err := ValidateTaskCandidateObservationRequest(request); err != nil {
		return TaskCandidateObservation{}, false, err
	}
	return s.store.RecordCandidateObservation(ctx, TaskCandidateObservationCommand{
		Request: request, ObserverID: principal.UserID, ClientInstallationID: principal.ClientInstallationID, SessionTokenID: principal.TokenID,
	})
}

// ReadCurrentCandidateObservations returns only observations whose Task/plan
// revision and current immutable Workspace snapshot still match the supplied
// current-revision fence. Store performs the authoritative reread.
func (s *TaskCandidateObservationService) ReadCurrentCandidateObservations(ctx context.Context, principal identity.Principal,
	taskID string, taskRevision, planRevision int64) ([]TaskCandidateObservation, error) {
	if s == nil || s.store == nil || ctx == nil {
		return nil, domain.NewError(domain.CodeInvalidArgument, "task candidate observation service is unavailable")
	}
	if err := validateTaskCandidateObservationPrincipal(principal); err != nil {
		return nil, err
	}
	if !domain.ValidTaskID(taskID) || taskRevision < 0 || planRevision < 1 {
		return nil, domain.InvalidArgument("task_candidate_observation", "Task candidate observation read fence is invalid")
	}
	return s.store.ReadCurrentCandidateObservations(ctx, principal.UserID, principal.ClientInstallationID, principal.TokenID,
		taskID, taskRevision, planRevision)
}

func validateTaskCandidateObservationPrincipal(principal identity.Principal) error {
	if principal.Kind != identity.KindSession || principal.Role != identity.RoleUser || !domain.ValidUserID(principal.UserID) ||
		!domain.ValidTokenID(principal.TokenID) || !domain.ValidClientInstallationID(principal.ClientInstallationID) ||
		principal.HostScope != "" || principal.HostGeneration != 0 || principal.ReplicaWorkspaceID != "" ||
		principal.BindingVersion != 0 || len(principal.HostIDs) != 0 || len(principal.WorkspaceIDs) != 0 || len(principal.Scopes) != 0 {
		return domain.NewError(domain.CodeUnauthenticated, "authenticated installed client session required")
	}
	return nil
}

func ValidateTaskCandidateObservationRequest(request TaskCandidateObservationRequest) error {
	if !domain.ValidTaskID(request.TaskID) || request.TaskRevision < 0 || request.PlanRevision < 1 ||
		!validTaskCandidateObservationRequirementID(request.RequirementID) || !validTaskCandidateObservationEventID(request.ClientEventID) ||
		!validTaskCandidateObservationBuildIdentity(request.ClientBuildIdentity) ||
		!validTaskCandidateObservationSurface(request.Surface) || !validTaskCandidateObservationText(request.InputAction) ||
		!validTaskCandidateObservationText(request.ExpectedPostcondition) || !validTaskCandidateObservationResult(request.ObservedResult) ||
		!validTaskCandidateObservationEvidenceRef(request.EvidenceRef) {
		return domain.InvalidArgument("task_candidate_observation", "Task candidate observation is invalid")
	}
	return nil
}

func validTaskCandidateObservationBuildIdentity(value string) bool {
	if len(value) < 1 || len(value) > 128 || strings.TrimSpace(value) != value || !utf8.ValidString(value) {
		return false
	}
	for _, character := range value {
		if (character >= 'a' && character <= 'z') || (character >= 'A' && character <= 'Z') ||
			(character >= '0' && character <= '9') || strings.ContainsRune("._:+-", character) {
			continue
		}
		return false
	}
	return true
}

func validTaskCandidateObservationRequirementID(value task.PlanVerificationRequirementID) bool {
	raw := string(value)
	if len(raw) != len("rq_")+64 || !strings.HasPrefix(raw, "rq_") {
		return false
	}
	for _, character := range raw[len("rq_"):] {
		if (character < '0' || character > '9') && (character < 'a' || character > 'f') {
			return false
		}
	}
	return true
}

func validTaskCandidateObservationEventID(value string) bool {
	if len(value) < 1 || len(value) > maxTaskCandidateObservationEventID || strings.TrimSpace(value) != value {
		return false
	}
	for index, character := range value {
		if (character >= 'a' && character <= 'z') || (character >= 'A' && character <= 'Z') ||
			(character >= '0' && character <= '9') || (index > 0 && strings.ContainsRune("._:-", character)) {
			continue
		}
		return false
	}
	return true
}

func validTaskCandidateObservationSurface(value string) bool {
	if value == "" || len(value) > maxTaskCandidateObservationSurface || strings.TrimSpace(value) != value || !utf8.ValidString(value) {
		return false
	}
	for _, character := range value {
		if character < 0x21 || character == 0x7f || character == '\\' {
			return false
		}
	}
	return true
}

func validTaskCandidateObservationText(value string) bool {
	return value != "" && len(value) <= maxTaskCandidateObservationText && strings.TrimSpace(value) == value &&
		utf8.ValidString(value) && !strings.ContainsRune(value, '\x00')
}

func validTaskCandidateObservationResult(value TaskCandidateObservationResult) bool {
	return value == TaskCandidateObservationPass || value == TaskCandidateObservationFail || value == TaskCandidateObservationInconclusive
}

func validTaskCandidateObservationEvidenceRef(value TaskCandidateObservationEvidenceRef) bool {
	switch value.Kind {
	case TaskCandidateObservationEvidenceArtifact:
		return domain.ValidArtifactID(value.ID)
	case TaskCandidateObservationEvidenceStep:
		return domain.ValidStepID(value.ID)
	default:
		return false
	}
}
