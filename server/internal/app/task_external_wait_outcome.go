package app

import (
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"morde/server/internal/domain/task"
)

// TaskExternalWaitOutcome is the user-safe projection of a durable external
// wait. It intentionally excludes operation, call, lease, and internal
// requirement identifiers.
type TaskExternalWaitOutcome struct {
	TaskRevision   int64
	WaitSequence   int64
	State          task.WaitState
	Requirements   []string
	WakeEventTypes []string
	RecheckAt      *time.Time
	ExpiresAt      time.Time
	ExpiryAction   task.WaitExpiryAction
}

// ProjectTaskExternalWaitOutcome resolves the wait's internal requirement
// identities to the statements from the same current plan before exposing it
// to Task detail readers.
func ProjectTaskExternalWaitOutcome(current task.Task, plan *task.Plan, wait *task.TaskWait) (*TaskExternalWaitOutcome, error) {
	if wait == nil {
		return nil, nil
	}
	if current.CurrentRevision == nil || current.DesiredRevision == nil || *current.CurrentRevision != *current.DesiredRevision ||
		wait.TaskID != current.ID || wait.OwnerID != current.OwnerID || wait.TaskRevision != *current.CurrentRevision ||
		wait.WaitSequence < 1 || wait.ExpiresAt.IsZero() ||
		(wait.State != task.WaitStateActive && wait.State != task.WaitStateReady && wait.State != task.WaitStateExpired) ||
		(wait.ExpiryAction != task.WaitExpiryResume && wait.ExpiryAction != task.WaitExpiryPause) ||
		len(wait.WakeEventTypes) == 0 || len(wait.WakeEventTypes) > 5 ||
		(wait.RecheckAt != nil && wait.RecheckAt.After(wait.ExpiresAt)) {
		return nil, errors.New("external wait outcome is invalid for the current Task")
	}
	switch current.WaitingReason {
	case task.WaitingReasonExternalConditions:
		if current.Status != task.StatusQueued || (wait.State != task.WaitStateActive && wait.State != task.WaitStateReady) {
			return nil, errors.New("active external wait outcome does not match Task status")
		}
	case task.WaitingReasonExternalConditionsExpired:
		if current.Status != task.StatusPaused || wait.State != task.WaitStateExpired || wait.ExpiryAction != task.WaitExpiryPause {
			return nil, errors.New("expired external wait outcome does not match Task status")
		}
	default:
		return nil, errors.New("external wait outcome has no matching waiting reason")
	}
	if plan == nil || plan.TaskRevision != *current.CurrentRevision || plan.RequirementManifest == nil {
		return nil, errors.New("external wait outcome has no current requirement manifest")
	}
	statements := make(map[string]string, len(plan.RequirementManifest.Obligations))
	for _, obligation := range plan.RequirementManifest.Obligations {
		statement := strings.TrimSpace(obligation.Statement)
		if obligation.ID == "" || statement == "" || len(statement) > 2048 || !utf8.ValidString(statement) || strings.ContainsRune(statement, '\x00') {
			return nil, errors.New("external wait requirement statement is invalid")
		}
		statements[string(obligation.ID)] = statement
	}
	if len(wait.BlockedRequirementIDs) == 0 || len(wait.BlockedRequirementIDs) > 64 {
		return nil, errors.New("external wait has no blocked requirements")
	}
	requirements := make([]string, 0, len(wait.BlockedRequirementIDs))
	seenRequirements := make(map[string]struct{}, len(wait.BlockedRequirementIDs))
	for _, id := range wait.BlockedRequirementIDs {
		statement, ok := statements[id]
		if !ok {
			return nil, errors.New("external wait requirement is not in the current plan")
		}
		if _, exists := seenRequirements[id]; exists {
			return nil, errors.New("external wait requirement is duplicated")
		}
		seenRequirements[id] = struct{}{}
		requirements = append(requirements, statement)
	}
	eventTypes := append([]string(nil), wait.WakeEventTypes...)
	for _, eventType := range eventTypes {
		if _, ok := cloudDSHTaskWaitEventTypes[eventType]; !ok {
			return nil, errors.New("external wait event type is invalid")
		}
	}
	expiresAt := wait.ExpiresAt.UTC()
	var recheckAt *time.Time
	if wait.RecheckAt != nil {
		value := wait.RecheckAt.UTC()
		recheckAt = &value
	}
	return &TaskExternalWaitOutcome{
		TaskRevision: *current.CurrentRevision, WaitSequence: wait.WaitSequence, State: wait.State,
		Requirements: requirements, WakeEventTypes: eventTypes, RecheckAt: recheckAt,
		ExpiresAt: expiresAt, ExpiryAction: wait.ExpiryAction,
	}, nil
}
